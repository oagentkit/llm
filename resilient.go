// 本文件族是弹性 LLM 客户端（多模型降级链 + 熔断 + 预算短路 + 窗口自适应）。
//
// 降级决策矩阵：
//   - 429 rate limit   → 不重试同模型，立即切换（不同模型限速池独立）
//   - 5xx/网络/超时     → 同模型快速重试，仍败切换
//   - context too long → 不重试同模型，切换（大窗口备选可能救）
//   - 输出截断          → 提升 MaxTokens 重试，仍败切换
//   - 401/403          → 不重试同模型，切换（各 Provider 独立 APIKey）
//   - ctx 取消/预算耗尽 → 全链中止
//
// （包级总览见 client.go 的唯一 package doc——Go 只认第一份。）

package llm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/oekit/concurrency/breaker"

	"github.com/oagentkit/llm/port"
)

// Generator LLM 生成接口：*Client 与 *Resilient 都满足，调用方无感切换。
type Generator interface {
	Generate(ctx context.Context, stage string, msgs []*schema.Message) (*schema.Message, error)
	GenerateJSON(ctx context.Context, stage string, msgs []*schema.Message, out any) error
	// UsedTokens 返回该客户端累计消耗的 token 数（无预算绑定时返回 0）。
	UsedTokens() int
	// RawModel 返回底层 eino 模型（供 ReAct agent 等需要裸模型的场景；
	// Resilient 返回带 failover 的链模型）。返回的模型**带计量层**——裸模型
	// 直驱路径同样记账并在调用前做预算判定（裸模型直驱不再绕过预算）。
	RawModel() model.BaseChatModel
}

// 编译期断言。
var (
	_ Generator = (*Client)(nil)
	_ Generator = (*Resilient)(nil)
)

// BudgetInjector 可选接口：支持运行时注入任务级预算（Dispatcher fan-out 场景）。
// 调用方通过类型断言检测；不实现则预算保持构造时的值。
type BudgetInjector interface {
	WithBudget(b TokenAccountant) Generator
}

// BudgetHolder 可选接口：暴露 Generator 绑定的预算累计器。
// 聚合方（StageRouter.UsedTokens）按记账器身份去重——指针实现按指针身份，
// 值实现按内容（见 stage_router.go 的 accountantKey，#81）；
// 各链共享同一 Budget 时逐链求和会按链数倍增。
type BudgetHolder interface {
	BoundBudget() TokenAccountant
}

// WithBudget Client 的预算注入：浅拷贝（Client 只含无锁值字段，Budget 指针共享是有意为之）。
// typed-nil 与 nil 同口径：不绑定预算（与 port.WithBudget llm#328 同一判据）。
func (c *Client) WithBudget(b TokenAccountant) Generator {
	if isNilValue(b) {
		b = nil
	}
	c2 := *c
	c2.Budget = b
	return &c2
}

// WithBudget Resilient 的预算注入：显式构造新实例（Resilient 含互斥字段不可
// 浅拷贝——`*r` 会触发 vet copylocks）。chain/breakers 共享原实例（熔断状态
// 跨任务全局），Budget 指向任务级。
//
// ⚠ 字段清单必须与 Resilient 结构体保持同步（llm#131 教训：PriceTable 是在
// OnFallback 之后加进结构体的，手工列举漏抄 ⇒ 任务级 fan-out 实例静默回落
// 内建参考价，同一笔调用金额差 240 倍）。防回归护栏：
// TestResilientWithBudgetCopiesAllFields_Issue131（反射逐字段比对，新增字段
// 漏抄立即翻红）——改本函数前先跑它。
func (r *Resilient) WithBudget(b TokenAccountant) Generator {
	if isNilValue(b) {
		b = nil // typed-nil 与 nil 同口径：不绑定预算（与 port.WithBudget 同判据）
	}
	return &Resilient{
		chain:      r.chain,
		cfg:        r.cfg,
		breakers:   r.breakers,
		Budget:     b,
		Limiter:    r.Limiter,
		Tracker:    r.Tracker,
		OnUsage:    r.OnUsage,
		OnFallback: r.OnFallback,
		PriceTable: r.PriceTable,
	}
}

// Attempt 单模型尝试记录（AttemptError 的组成部分）。
type Attempt struct {
	Provider string
	Model    string
	// Err error 类型（v0.11 起不再折损为 string）：errors.Is/As 经
	// AttemptError.Unwrap 可直达 RequestError/context.Canceled 等——下游无须
	// 对聚合文案做文本分类（多模型聚合文本里 429 与 401 共存时文本分类结果
	// 取决于 marker 优先级，不可靠）。
	Err      error
	Duration time.Duration
}

// AttemptError 全部模型失败的聚合错误（含每个模型的失败原因链）。
type AttemptError struct {
	Stage    string
	Attempts []Attempt
	// BreakerSkipped 被熔断跳过（未真正尝试）的模型数——仅入 Error 文案，
	// 区分"链上真失败 N 个"与"另 M 个熔断未试"。
	BreakerSkipped int
}

func (e *AttemptError) Error() string {
	var parts []string
	for _, a := range e.Attempts {
		msg := "<nil>"
		if a.Err != nil {
			msg = a.Err.Error()
		}
		parts = append(parts, fmt.Sprintf("%s(%s): %s", a.Provider, a.Model, msg))
	}
	s := fmt.Sprintf("llm: %s 全部 %d 个模型失败: %s", e.Stage, len(e.Attempts), strings.Join(parts, " → "))
	if e.BreakerSkipped > 0 {
		s += fmt.Sprintf("（另有 %d 个模型熔断跳过未尝试）", e.BreakerSkipped)
	}
	return s
}

// Unwrap 暴露各模型的原始错误链（Go 多错误 Unwrap 约定）：errors.Is/As 穿透
// 聚合错误直达底层错误类型。
func (e *AttemptError) Unwrap() []error {
	errs := make([]error, 0, len(e.Attempts))
	for _, a := range e.Attempts {
		if a.Err != nil {
			errs = append(errs, a.Err)
		}
	}
	return errs
}

// ResilientConfig 弹性客户端配置。
type ResilientConfig struct {
	// RetriesPerModel 每模型重试次数（**不含首次**），默认 2（= 最多 3 次尝试）。
	//
	// ⚠ 口径与 Client.MaxRetries 不同（llm#265）：Client.MaxRetries 是「尝试
	// 次数（含首次）」（配 3 = 发 3 次），本字段是「重试次数（不含首次）」
	// （配 3 = 发 4 次）；port.WithRetries 与本字段同口径。
	RetriesPerModel int
	// BreakerTrip 模型熔断阈值（连续失败次数），默认 3。
	BreakerTrip int
	// BreakerCooldown 模型熔断冷却期，默认 5 分钟。
	BreakerCooldown time.Duration // BaseDelay 重试退避基准，默认 2s（测试可调小）。
	BaseDelay       time.Duration
	// MaxDelay 重试退避上限，默认 30s。
	MaxDelay time.Duration
	// BreakerProbeTimeout 熔断半开探测的单次时限。缺省按「单模型一次完整尝试」
	// 推导：(RetriesPerModel+1) 次尝试 × (MaxDelay + 90s 预算)。该值必须覆盖
	// tryOneProvider 的最长在途时间——否则 Breakers 会把超时探测判为失联并
	// 放行并发新探测，半开「单探测隔离」失效（v0.10.28 审计修复）。
	BreakerProbeTimeout time.Duration
}

func (c *ResilientConfig) fillDefaults(attemptBudget time.Duration) {
	if c.RetriesPerModel <= 0 {
		c.RetriesPerModel = 2
	}
	if c.BreakerTrip <= 0 {
		c.BreakerTrip = defaultBreakerTrip
	}
	if c.BreakerCooldown <= 0 {
		c.BreakerCooldown = defaultBreakerCooldown
	}
	if c.BaseDelay <= 0 {
		c.BaseDelay = 2 * time.Second
	}
	if c.MaxDelay <= 0 {
		c.MaxDelay = 30 * time.Second
	}
	if c.BreakerProbeTimeout <= 0 {
		// 单模型最坏在途 = (重试+1) 次 × (退避上限 + 单次尝试预算)。尝试预算
		c.BreakerProbeTimeout = time.Duration(c.RetriesPerModel+1) * (c.MaxDelay + attemptBudget)
	}
}

// timeoutProvider 可选接口：Provider 可声明单次尝试超时。
type timeoutProvider interface {
	AttemptTimeout() time.Duration
}

// probeBudgetProvider 可选能力：Provider 显式声明单次尝试的**真实在途上限**
// （llm#197）。注入 HTTPClient 的 provider 的 AttemptTimeout() 恒为 0（超时归
// 注入方 own，llm#143）——链层的 BreakerProbeTimeout 缺省推导失去真实在途
// 上限，塌回 90s 缺省：宿主注入长超时（10–15min 长生成）时半开探测的真实
// 在途可超探测时限，被判失联并放行并发新探测，半开「单探测隔离」失效
// （v0.10.28 审计修复的洞在注入路径上原样回来）。实现本接口把注入方的 HTTP
// 超时（或自定的在途预算）声明出来，推导才有据。
type probeBudgetProvider interface {
	ProbeBudget() time.Duration
}

// Resilient 弹性 LLM 客户端。
//
// 与 *Client 方法签名一致（满足 Generator），可作 drop-in 替换。
// 额外能力：多模型降级、按模型熔断、预算短路、每模型窗口自适应 fitInput。
type Resilient struct {
	chain    *FallbackChain
	cfg      ResilientConfig
	breakers *breakers

	// Budget 任务 token 预算（nil = 不限）。耗尽时全链短路。
	Budget TokenAccountant
	// Limiter 全局限速器（所有模型共享；nil = 不限速）。Waiter 最小面（Client.Limiter 同型）。
	Limiter Waiter
	// Tracker 成本追踪器（nil = 不追踪）。记账跟随实际执行的模型。
	Tracker *CostTracker
	// PriceTable 价表（nil = llm 内建价表）。
	//
	// 单价解析优先级：Provider 显式给价（PricedProvider / CostPer1KTokens）
	// > 按模型名查本表。**都查不到时记为「价格未知」**（CostRecord.PriceStatus
	// = PriceUnpriced），不是 0 成本——否则成本看板恒为 0 而无人察觉。
	PriceTable *PriceTable
	// OnUsage token 使用回调（model = 实际执行的模型）。
	OnUsage func(model, stage string, prompt, completion int)
	// OnFallback 降级事件回调（from = 失败模型，to = 切换到的模型）。
	OnFallback func(from, to, stage, reason string)

	mu        sync.Mutex
	lastModel string // 最近一次成功调用使用的模型
}

// NewResilient 创建弹性客户端。空 Provider 列表报错；逐元素 nil/typed-nil
// fail-fast（llm#140）——条件装配（配置驱动的构造）最容易产出 nil 元素
// （queue#71 同款纪律），此前首次 Generate 在 stepChain 的 p.ModelName() 上
// panic 给调用方 goroutine，弹性库不能把崩溃带给宿主。
func NewResilient(chain *FallbackChain, cfg ResilientConfig) (*Resilient, error) {
	if chain == nil || len(chain.Providers) == 0 {
		return nil, fmt.Errorf("llm: Resilient 需要至少一个 Provider")
	}
	for i, p := range chain.Providers {
		if isNilProvider(p) {
			return nil, fmt.Errorf("llm: Resilient 链上第 %d 个 Provider 为 nil（含 typed-nil，条件装配请过滤后再入链）", i)
		}
	}
	// 尝试预算 = max(90s, 链上 provider 声明的单次尝试限时/真实在途上限)——
	// 探测时限推导须覆盖最坏在途（长超时配置下半开隔离才不失效）。
	// ProbeBudget 优先（llm#197）：注入 HTTPClient 的 provider 的
	// AttemptTimeout() 恒为 0，真实在途上限只能由注入方经 ProbeBudget 声明。
	budget := 90 * time.Second
	for _, p := range chain.Providers {
		if pb, ok := p.(probeBudgetProvider); ok {
			if d := pb.ProbeBudget(); d > budget {
				budget = d
				continue
			}
		}
		if tp, ok := p.(timeoutProvider); ok {
			if d := tp.AttemptTimeout(); d > budget {
				budget = d
			}
		}
	}
	cfg.fillDefaults(budget)
	return &Resilient{
		chain: chain,
		cfg:   cfg,
		breakers: newBreakers(
			breaker.WithConsecutiveFailures(cfg.BreakerTrip),
			breaker.WithCooldown(cfg.BreakerCooldown),
			breaker.WithProbeTimeout(cfg.BreakerProbeTimeout)),
	}, nil
}

// BreakerProbeTimeout 返回生效的熔断半开探测时限（llm#197 观测面）。未显式
// 配置时按「单模型最坏在途」推导：(RetriesPerModel+1) × (MaxDelay + 尝试预算)，
// 尝试预算 = 链上 provider 声明的 ProbeBudget/AttemptTimeout 与 90s 下限的
// 较大者。注入 HTTPClient 且未声明 ProbeBudget（或声明 0 = 注入方依赖请求级
// ctx、在途上限未知）时尝试预算塌回 90s 缺省——宿主真实在途可超推导值时
// **必须显式配置** ResilientConfig.BreakerProbeTimeout，否则半开「单探测隔离」
// 可能失效（探测被判失联并放行并发新探测）。
func (r *Resilient) BreakerProbeTimeout() time.Duration { return r.cfg.BreakerProbeTimeout }

// LastModel 返回最近一次成功调用使用的模型名（无成功调用返回空）。
func (r *Resilient) LastModel() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastModel
}

// String 返回降级链描述（如 "openai(gpt-4o) → openai(deepseek-v4)"）。
func (r *Resilient) String() string {
	names := make([]string, len(r.chain.Providers))
	for i, p := range r.chain.Providers {
		names[i] = fmt.Sprintf("%s(%s)", p.Name(), p.ModelName())
	}
	return strings.Join(names, " → ")
}

// PrimaryModel 返回主模型的 BaseChatModel（供 eino agent 工具表使用）。
func (r *Resilient) PrimaryModel() model.BaseChatModel {
	if p := r.chain.Primary(); p != nil {
		return p.Model()
	}
	return nil
}

// RawModel Generator 接口实现：等价 RawModelWithFailover()——裸模型路径同样获得
// 链式降级（v0.10.9 起不再返回未装饰的主模型；要主模型裸实例用 PrimaryModel）。
//
// ⚠ 行为变化（裸模型直驱不再绕过预算）：此路径现已受 Budget/Tracker 约束——
// 每个链节的模型都包了计量层（rawmodel.go），每次物理尝试各记一次账（失败的
// 也记），并在**调用前**做预算判定（口径与 walkChain/stepChain 一致）：预算耗尽
// 直接报错，**不调底层模型**。仍不受约束的是熔断与限速（failover 薄切换刻意
// 不做这两样——薄切换语义不变）。
func (r *Resilient) RawModel() model.BaseChatModel { return r.RawModelWithFailover() }

// RawModelWithFailover 把整条 Provider 链包装成一个带 failover 的 BaseChatModel：
// ReAct 等裸模型路径按链序降级，不再静默丢弃降级链（此前 RawModel 返回未装饰的
// 主模型——链/熔断只覆盖 Generate/GenerateJSON，两条路径两套命运）。语义与
// FailoverModel 一致：薄切换（无熔断/限速/同模型重试），全败上抛末个模型错误，
// 切换经 OnFallback 观测。
//
// 计量：每个链节的模型各自包一层计量模型——降级链上每次物理尝试（失败的也记）
// 各记一次账，不会因 failover 把多跳尝试合并成一笔；FailoverModel 自身不记账，
// 故同一笔物理调用只记一次（无双计）。记账出口与 Resilient.Generate 路径同源
// （buildClient）：任务预算 r.Budget、OnUsage（model = 实际执行的模型）、
// Tracker 成本。stage 打 RawModelStage（"raw_model"）。
func (r *Resilient) RawModelWithFailover() model.BaseChatModel {
	ps := r.chain.Providers
	links := make([]ChainLink, len(ps))
	for i, p := range ps {
		links[i] = ChainLink{Model: r.meteredProviderModel(p), Name: p.ModelName()}
	}
	fm := NewFailoverModel(links...)
	fm.OnFailover = func(from, to, _ string) {
		if r.OnFallback != nil {
			r.OnFallback(from, to, RawModelStage, "切换备选模型")
		}
	}
	return fm
}

// meteredProviderModel provider 链节的计量版裸模型。
//
// nil 链节原样交出——FailoverModel 的 nil 链节防御接管（报「failover 链含
// nil 模型」），不在本层判死。
//
// 记账出口复用 buildClient：任务预算（r.Budget）、OnUsage（model = 该链节的
// 模型名）、Tracker 成本——与 Resilient.Generate 路径同一套口径与单价解析。
// provider 的模型若本身已是计量模型（宿主自建 Provider 适配器包着已计量的
// 模型），取其内层裸模型由本层统一记账——同一笔物理调用只记一次。
func (r *Resilient) meteredProviderModel(p Provider) model.BaseChatModel {
	raw := p.Model()
	if isNilModel(raw) {
		return raw
	}
	return newMeteredModel(raw, r.buildClient(p), RawModelStage)
}

// UsedTokens Generator 接口实现：返回预算累计消耗。
func (r *Resilient) UsedTokens() int {
	if !isNilValue(r.Budget) {
		return r.Budget.Used()
	}
	return 0
}

// BoundBudget 返回绑定的预算累计器（可 nil）。BudgetHolder 接口实现。
// typed-nil 与 nil 同口径返回 nil，不把会 panic 的壳交给聚合方。
func (r *Resilient) BoundBudget() TokenAccountant {
	if isNilValue(r.Budget) {
		return nil
	}
	return r.Budget
}

// Generate 弹性生成：按链序尝试各 Provider，全部失败返回 *AttemptError。
func (r *Resilient) Generate(ctx context.Context, stage string, msgs []*schema.Message) (*schema.Message, error) {
	out, _, err := r.generateWithTrace(ctx, stage, msgs)
	return out, err
}

// GenerateJSON 弹性 JSON 生成：每模型内部含解析失败回喂重试，仍败切换下一模型。
func (r *Resilient) GenerateJSON(ctx context.Context, stage string, msgs []*schema.Message, out any) error {
	_, err := r.generateJSONWithTrace(ctx, stage, msgs, out)
	return err
}

// generateWithTrace 带尝试链的生成核心。
func (r *Resilient) generateWithTrace(ctx context.Context, stage string, msgs []*schema.Message) (*schema.Message, []Attempt, error) {
	var out *schema.Message
	attempts, err := r.walkChain(ctx, stage, func(p Provider) error {
		o, e := r.tryOneProvider(ctx, p, stage, msgs)
		if e != nil {
			return e
		}
		out = o
		return nil
	})
	if err != nil {
		return nil, attempts, err
	}
	return out, attempts, nil
}

// generateJSONWithTrace 带尝试链的 JSON 生成核心。
func (r *Resilient) generateJSONWithTrace(ctx context.Context, stage string, msgs []*schema.Message, out any) ([]Attempt, error) {
	return r.walkChain(ctx, stage, func(p Provider) error {
		return r.tryOneProviderJSON(ctx, p, stage, msgs, out)
	})
}

// walkChain 降级链遍历骨架（Generate/GenerateJSON 共用）：预算逐 provider 复查 →
// 熔断跳过 → nil model 防御 → try 单模型尝试 → 成功记熔断/记模型返回，失败配对
// Failure、记 attempt、发 OnFallback。ctx 取消中止全链；全部熔断/链空返回
// 带原因的错误而非误导性的"0 个模型失败"。
func (r *Resilient) walkChain(ctx context.Context, stage string, try func(p Provider) error) ([]Attempt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !isNilValue(r.Budget) && r.Budget.Remaining() <= 0 {
		return nil, budgetExhausted(stage, r.Budget.Used())
	}

	var attempts []Attempt
	breakerSkipped := 0
	for i, p := range r.chain.Providers {
		done, att, skipped, fatal := r.stepChain(ctx, stage, p, i, try)
		if skipped {
			breakerSkipped++
			continue
		}
		if att != nil {
			attempts = append(attempts, *att)
		}
		if fatal != nil {
			return attempts, fatal
		}
		if done {
			return attempts, nil
		}
	}
	return attempts, chainExhaustedError(stage, attempts, breakerSkipped)
}

// stepChain 单个 provider 的链上推进：预算复查 → 熔断/nil 防御 → try。
// skipped=熔断跳过；fatal 非 nil 时调用方应带上已有 attempts 中止（预算耗尽/ctx 取消）。
func (r *Resilient) stepChain(ctx context.Context, stage string, p Provider, idx int, try func(p Provider) error) (done bool, att *Attempt, skipped bool, fatal error) {
	// 预算逐 provider 复查：截断记账后本链内仍会继续烧，越早短路越省钱
	if !isNilValue(r.Budget) && r.Budget.Remaining() <= 0 {
		return false, nil, false, budgetExhausted(stage, r.Budget.Used())
	}
	// 熔断中的模型直接跳过（不记录为 attempt——没真正尝试）
	gen, ok := r.breakers.Allow(ctx, p.ModelName())
	if !ok {
		return false, nil, true, nil
	}
	// nil model 防御：Allow 已放行（可能占用半开探测配额），必须配对 Failure
	if isNilModel(p.Model()) {
		r.breakers.Failure(ctx, p.ModelName(), gen)
		return false, &Attempt{Provider: p.Name(), Model: p.ModelName(), Err: fmt.Errorf("provider.Model() 为 nil")}, false, nil
	}
	done, att, fatal = r.tryProvider(ctx, stage, p, idx, gen, try)
	if fatal != nil {
		return false, att, false, fatal
	}
	if done {
		return true, nil, false, nil
	}
	if ctx.Err() != nil {
		return false, att, false, ctx.Err()
	}
	return false, att, false, nil
}

// chainExhaustedError 链走完仍失败的收口错误。全部被熔断跳过时 attempts 为空——
// "全部 0 个模型失败"极具误导性，须给出真实原因。
func chainExhaustedError(stage string, attempts []Attempt, breakerSkipped int) error {
	if len(attempts) == 0 {
		if breakerSkipped > 0 {
			return fmt.Errorf("llm: %s 全部 %d 个模型均处于熔断冷却中，未发起任何尝试", stage, breakerSkipped)
		}
		return fmt.Errorf("llm: %s 降级链为空", stage)
	}
	return &AttemptError{Stage: stage, Attempts: attempts, BreakerSkipped: breakerSkipped}
}

// tryProvider 单次链上尝试：成功收口 / 失败记账 + OnFallback。
// done=true 表示全链成功可返回；att 为需并入 attempts 的失败记录（成功时 nil）；
// fatal 非 nil 表示全链中止（预算耗尽等全局闸门事件，调用方不得再试下一环）。
//
// 熔断计量的是**模型健康**：本地/门禁类失败（llm#307）不计 Failure——
//   - 预算耗尽（port.ErrBudgetExhausted）：全局预算事件，Abandon 腾出探测位
//     后按 fatal 全链中止（与 walkChain/stepChain 入口闸同口径）；
//   - fitInput 本地收敛失败（context too long）：输入形态与该 Provider 窗口
//     配置的失配，模型一次都没被调用——Abandon 腾位、不发 OnFallback，仅记
//     Attempt 交链上下一环。健康模型零调用零失败不得被这类失败熔断。
func (r *Resilient) tryProvider(ctx context.Context, stage string, p Provider, idx int, gen uint64, try func(p Provider) error) (done bool, att *Attempt, fatal error) {
	start := time.Now()
	err := try(p)
	if err == nil {
		r.breakers.Success(p.ModelName(), gen)
		r.rememberModel(p.ModelName())
		return true, nil, nil
	}
	if ctx.Err() != nil {
		// 用户主动中止：结果未知，走 Abandon（解除半开探测占位、不计失败
		// 统计——Failure 曾让连续 3 次用户取消把模型熔断 5 分钟）
		r.breakers.Abandon(p.ModelName(), gen)
		return false, nil, nil
	}
	// 预算耗尽：全局闸门事件，不是模型健康失败（llm#307）——Abandon 释放
	// 本次放行的探测位、不记 Failure，全链 fatal 中止（与入口闸同口径）。
	if errors.Is(err, port.ErrBudgetExhausted) {
		r.breakers.Abandon(p.ModelName(), gen)
		return false, nil, err
	}
	// 本地输入拟合失败（context too long）：输入形态与该 Provider 窗口配置
	// 的失配，模型一次都没被调用——不是模型健康失败。不记 Failure、不发
	// OnFallback（观测面不把本地门禁误报成降级切换），仅记 Attempt 交下一环。
	if _, ok := errors.AsType[*errLocalFitInput](err); ok {
		r.breakers.Abandon(p.ModelName(), gen)
		att = &Attempt{
			Provider: p.Name(), Model: p.ModelName(),
			Err: err, Duration: time.Since(start),
		}
		return false, att, nil
	}
	// 真实模型失败：配对 Failure（含半开探测占位的解除）
	r.breakers.Failure(ctx, p.ModelName(), gen)
	att = &Attempt{
		Provider: p.Name(), Model: p.ModelName(),
		Err: err, Duration: time.Since(start),
	}
	if r.OnFallback != nil {
		// to = 降级链上的下一个模型（链尾为空串）
		to := ""
		if idx+1 < len(r.chain.Providers) {
			to = r.chain.Providers[idx+1].ModelName()
		}
		r.OnFallback(p.ModelName(), to, stage, err.Error())
	}
	return false, att, nil
}

// tryOneProvider 单 Provider 内部：复制 msgs（防 fitInput 污染调用方）→
// 按该 Provider 窗口裁剪 → 委托 Client.generateRetry 单模型重试骨架
// （每次尝试独立受 AttemptTimeout 约束；chainFallback——上层链有备选模型）。
// prepare 复制消息 + 装配单模型 Client + fitInput（Generate 路径专用——
// generateRetry 直接消费已裁剪副本）。fitInput 收敛失败返回可诊断错误
// （llm#188：错误文案带 context too long marker → 确定性失败 → 切下一环，
// 不在本环重试白烧）。JSON 路径走 GenerateJSON 自身的 copy+fit，不经此函数，
// 避免双份裁剪。
func (r *Resilient) prepare(p Provider, msgs []*schema.Message) (*Client, []*schema.Message, error) {
	msgsCopy := copyMsgs(msgs)
	c := r.buildClient(p)
	fitted, err := c.fitInput(msgsCopy)
	if err != nil {
		return nil, nil, &errLocalFitInput{err: err}
	}
	return c, fitted, nil
}

// errLocalFitInput 本地输入拟合失败（context too long）的类型化载体：
// 与模型健康无关——tryProvider 据此跳过熔断 Failure 与 OnFallback，仅记
// Attempt（llm#307）。Unwrap 保留原始错误链（errors.Is/As 与文案分类不变）。
type errLocalFitInput struct{ err error }

func (e *errLocalFitInput) Error() string { return e.err.Error() }

func (e *errLocalFitInput) Unwrap() error { return e.err }

// attemptTimeoutOf 提取 Provider 声明的单次尝试超时（未声明 = 0）。
func attemptTimeoutOf(p Provider) time.Duration {
	if tp, ok := p.(timeoutProvider); ok {
		return tp.AttemptTimeout()
	}
	return 0
}

func (r *Resilient) tryOneProvider(ctx context.Context, p Provider, stage string, msgs []*schema.Message) (*schema.Message, error) {
	c, msgsCopy, err := r.prepare(p, msgs)
	if err != nil {
		return nil, err
	}

	// 单次尝试超时：每次尝试独立计时。不能在循环外创建一次——否则 deadline
	// 覆盖全部重试 + 退避睡眠，首次尝试耗满后重试全部形同虚设。
	// （JSON 路径 tryOneProviderJSON 是刻意相反的接线——回喂重试共享一个
	// deadline，语义为"单次完整生成调用"；改任一侧前先读另一侧注释。）
	out, _, err := c.generateRetry(ctx, stage, msgsCopy, retryPolicy{
		maxAttempts:    r.cfg.RetriesPerModel + 1,
		base:           r.cfg.BaseDelay,
		ceil:           r.cfg.MaxDelay,
		chainFallback:  true,
		attemptTimeout: attemptTimeoutOf(p),
	})
	return out, err
}

// tryOneProviderJSON 单 Provider 的 JSON 生成（复用 Client.generateJSONFitted
// 的回喂重试）。不经 prepare：generateJSONFitted 每轮回喂自行 copy+fit，
// 再 prep 一遍是双份。
func (r *Resilient) tryOneProviderJSON(ctx context.Context, p Provider, stage string, msgs []*schema.Message, out any) error {
	c := r.buildClient(p)

	// 同 tryOneProvider：超时约束单次尝试，由回喂重试循环整体继承该
	// deadline——语义为"单次完整生成调用"的时限。
	// （与 Generate 路径的"每次尝试独立计时"刻意不同，互链见 tryOneProvider。）
	attemptCtx := ctx
	if d := attemptTimeoutOf(p); d > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}

	// 与 tryOneProvider 同 policy（含 chainFallback）：此前固定经
	// Client.GenerateJSON 按 Client 字段推导（buildClient 设 MaxRetries=1），
	// 同模型传输重试在 JSON 路径整体失效——一个瞬态 500 就切模型（第六轮
	// 审计）。attemptTimeout 不入 policy：外层 attemptCtx 已约束整个回喂重试。
	return c.generateJSONFitted(attemptCtx, stage, msgs, out, retryPolicy{
		maxAttempts:   r.cfg.RetriesPerModel + 1,
		base:          r.cfg.BaseDelay,
		ceil:          r.cfg.MaxDelay,
		chainFallback: true,
	})
}

// buildClient 为指定 Provider 构造单模型 Client（记账跟随该模型）。
func (r *Resilient) buildClient(p Provider) *Client {
	c := NewClient(p.Model(), p.ModelName(), r.Budget)
	c.ContextTokens = p.ContextTokens()
	c.MaxOutputTokens = p.MaxOutputTokens()
	c.Limiter = r.Limiter
	c.MaxRetries = 1 // 重试由 Resilient 统一控制，Client 内不再重试
	// 仅在确有记账出口时设置 OnUsage：恒设置会让 generateRetry 的 Client 记账
	// 标记误跳过 callbacks 侧的 NewUsageHandler（调用方可能只配了 callbacks）
	if r.OnUsage != nil || r.Tracker != nil {
		// 单价解析：Provider 显式给价优先，否则按模型名查价表。
		// priced=false = 价格未知（不记 0，见 CostRecord.PriceStatus）。
		price, priced := providerPrice(p, r.PriceTable)
		c.OnUsage = func(stage string, prompt, completion int) {
			if r.OnUsage != nil {
				r.OnUsage(p.ModelName(), stage, prompt, completion)
			}
			if r.Tracker != nil {
				if priced {
					r.Tracker.RecordPriced(p.ModelName(), stage, prompt, completion, price)
				} else {
					// 价格未知：记「未定价」而不是 0 成本——用量照记，成本口径显式留白。
					r.Tracker.RecordUnpriced(p.ModelName(), stage, prompt, completion)
				}
			}
		}
	}
	return c
}

// sameModelRetryable 判断错误是否值得在同一模型上重试（hint 由调用方携带，
// 免二次分类）。429（不同模型限速池独立，等待浪费时间）、context 超限与
// 401/403（确定性失败，但换模型/换凭证可能解决）→ 不重试同模型，交由降级链切换。
func sameModelRetryable(hint RetryHint, err error) bool {
	if err == nil {
		return true
	}
	if hint.IsRateLimit {
		return false
	}
	return hint.Retryable
}

// isNilValue 接口值的 nil 判定（含包装在接口里的 typed nil 指针）——家族
// 装饰器/注册面共用单源（llm#140/#310/#312）：只判 `v == nil` 会放行
// typed-nil，调用期在 nil 接收者上解引用 panic 进调用方 goroutine。
func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func:
		return rv.IsNil()
	}
	return false
}

// isNilModel 判断模型是否为 nil（含包装在接口里的 typed nil 指针）。
func isNilModel(m model.BaseChatModel) bool { return isNilValue(m) }

// isNilProvider 判断 Provider 是否为 nil（含包装在接口里的 typed nil 指针，
// 如 (*OpenAIProvider)(nil)——其方法内解引用字段会 panic，构造期就得拦下）。
func isNilProvider(p Provider) bool { return isNilValue(p) }

func (r *Resilient) rememberModel(name string) {
	r.mu.Lock()
	r.lastModel = name
	r.mu.Unlock()
}

// copyMsgs 浅拷贝消息切片（fitInput 替换元素时只影响副本）。
func copyMsgs(msgs []*schema.Message) []*schema.Message {
	return append([]*schema.Message(nil), msgs...)
}
