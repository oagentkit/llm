// 模型级限流退避装饰器（llm#100）：RawModel 直驱路径的 429 退避。
//
// llm 的弹性栈（Resilient 降级链 + 熔断 + 预算，Client.generateRetry 同模型
// 重试）只覆盖 Generator 自家的 Generate/GenerateJSON 路径；RawModel() 返回的
// 裸 eino 模型被 ReAct agent 等直接驱动（工具循环里逐轮调
// GenerateWithOptions/Stream）时，429 退避重试无人管——一次失败即硬错
// （消费方实证：bianque 为此手搓了完整装饰器，552 次 429 灭三专家）。
//
// 本装饰器把「单模型 429 退避」补到模型面，与 breaker/限速装饰器同族、可挂
// 包装链。分层关系：**装饰器管单模型退避，Resilient/FailoverModel 管跨模型
// 切换**——429 在本层耗尽 attempts 后上抛，交上层降级链决策。退避曲线与
// Client.generateRetry 同源——**曲线实现下沉在 port.BackoffCurve**（llm#263：
// 不依赖 eino 的位置，根包两条路径与窄接口链 port.Chain 共用同一份），
// Retry-After 单源复用 oekit/pkg/httpjson（传输层捕获 → sink → 取舍钳制），
// 错误侧回落按 httpx.RetryAfterHint 的同一契约取（需 WithRetryAfterFallback 开启）。
//
// 装饰位指引：本装饰器应包在限速治理层**之外**——
//
//	llm.WithRateLimitRetry(llmwrap.NewRateModel(inner, limiter))  // ✓
//
// 每次物理调用（含重试）都先过限速桶；退避等待本身不持任何在飞令牌，重试
// 重入限速层时重新排队，与 bianque 实证形态一致（包装位=并发治理之外，退避
// 等待不占在飞配额）。
//
// 刻意的边界：缺省只重试限流类失败（ClassifyLLMError→IsRateLimit）——本装饰器
// 的语义就是「429 退避」，非限流错误（401/上下文超限/截断/确定性 4xx）原样
// 上抛，交上层（Generator 重试骨架或降级链）按各自策略处置；WithRetryPredicate
// 可覆盖判定面，但退避曲线仍是限流档。流一旦建立即原样交还调用方（建流后的
// 流生命周期归消费方，本层不触碰——agent#77 的 exactly-once Close 纪律在
// 消费侧）。ctx 取消立即让位，不烧退避窗口。
package llm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cloudwego/eino/components"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/oagentkit/llm/port"
	"github.com/oekit/pkg/mathx"
)

// 缺省曲线 = bianque 生产实证形态（配额型供应商突发限流的踩坑收敛值：
// 指数 2s→32s 共 5 次 + 0.25 抖动——并行扇出场景多专家同拍撞限流，无抖动的
// 等比退避会整队同步重撞）。
const (
	defaultRetryAttempts    = 5 // 总尝试次数（含首次）
	defaultRetryBaseDelay   = 2 * time.Second
	defaultRetryMaxDelay    = 32 * time.Second
	defaultRetryJitterRatio = 0.25
)

// RateLimitRetryOption WithRateLimitRetry 的选项（命名遵矩阵 XxxOption 纪律）。
type RateLimitRetryOption func(*rateLimitRetryConfig)

// WithRetryAttempts 总尝试次数上限（含首次），<=0 取缺省 5。
func WithRetryAttempts(n int) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.attempts = n }
}

// WithRetryBaseDelay 退避基准（首拍等待），<=0 取缺省 2s。
func WithRetryBaseDelay(d time.Duration) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.base = d }
}

// WithRetryMaxDelay 退避封顶，<=0 取缺省 32s。
func WithRetryMaxDelay(d time.Duration) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.ceil = d }
}

// WithRetryJitterRatio 单边向上抖动比例 [0,1]（退避 ∈ [d, d(1+r))）：
// 0 = 关抖动（确定性，测试依赖）；缺省 0.25。越界取缺省。
func WithRetryJitterRatio(r float64) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.jitterRatio = r }
}

// WithOnRetry 重试观测钩子：在退避等待**结束后、下一次物理调用发起前**触发。
// attempt 是即将发起的物理调用序号（1 基，取值 2..attempts），lastErr 是上一次
// 物理失败原值。等待期 ctx 取消不会触发——该时点没有重试发生，若在「决定重试」
// 时点回调，取消路径会把「打算重试」谎报成「已重试」。
func WithOnRetry(fn func(attempt int, lastErr error)) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.onRetry = fn }
}

// WithOnExhausted 耗尽观测钩子：所有 attempts 都失败且末次失败仍被判可重试时
// **恰触发一次**。attempts 是总物理尝试数（含首次），lastErr 是末次物理失败。
// 非重试路径（非限流/谓词拒绝/ctx 取消）不触发。
func WithOnExhausted(fn func(attempts int, lastErr error)) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.onExhausted = fn }
}

// WithRetryPredicate 覆盖重试判定面（缺省 IsRateLimitError）。谓词只决定
// 「这次失败要不要再试」，不改变退避曲线（本装饰器恒用限流档曲线）。
// 传 nil 等价于不设置（回落到缺省判定面）。
func WithRetryPredicate(fn func(error) bool) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.retryPredicate = fn }
}

// WithRetryMinDelay 限流档最小等待地板（llm#267）。
//
//   - d > 0：地板 = d（地板本身仍以封顶 ceil 收口——地板不得高于封顶）；
//   - d <= 0：**关地板**（首拍即 Base，与 retry.Config{Delay, Exponential,
//     JitterRatio} 的逐拍曲线一致）。
//
// 缺省（不传本选项）维持既有行为：地板 = min(5s, ceil)——存量调用的等待序列
// 逐字节不变。地板本身是合理缺省（429 初撞不该 2s 就重撞），缺的是开关：
// 只借判定面、曲线完全跟根包的自持退避消费方需要一个能关掉地板的入口
// （WithRetryPredicate 只换「这次失败要不要再试」，不换曲线）。
func WithRetryMinDelay(d time.Duration) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) {
		c.minDelaySet = true
		if d > 0 {
			c.minDelay = d
			return
		}
		c.minDelay = 0
	}
}

// WithRetryAfterFallback 开启**错误侧** Retry-After 回落（llm#267）：
// ctx sink 无服务端建议时，改从本次失败包的错误链取建议（同一失败包带出的
// 建议，语义同源——契约与 oekit/concurrency/retry/httpx.RetryAfterHint 一致）。
//
// 缺省**关闭**：存量调用的等待序列逐字节不变（开/关是显式选择，不是行为
// 漂移）。需要开启的是**裸模型消费方**：不经 llm Client / 传输层包装时
// sink 里根本没有建议（sink 由 httpjson.RetryAfterTransport 捕获写入），
// 错误链才是建议的来处。
func WithRetryAfterFallback(enable bool) RateLimitRetryOption {
	return func(c *rateLimitRetryConfig) { c.retryAfterFallback = enable }
}

type rateLimitRetryConfig struct {
	attempts   int
	base, ceil time.Duration
	// jitterRatio 初始 -1（哨兵：未设置）——显式 0（关抖动）不得被缺省覆盖。
	jitterRatio float64
	// minDelay 限流档最小等待地板；minDelaySet=false ⇒ 缺省地板
	// （min(5s, ceil)，与既有曲线逐字等价）。minDelaySet=true 且 minDelay=0
	// ⇒ 关地板（WithRetryMinDelay 的 d<=0 档）。
	minDelay           time.Duration
	minDelaySet        bool
	retryAfterFallback bool
	onRetry            func(attempt int, lastErr error)
	onExhausted        func(attempts int, lastErr error)
	retryPredicate     func(error) bool
}

func (c *rateLimitRetryConfig) fillDefaults() {
	if c.attempts <= 0 {
		c.attempts = defaultRetryAttempts
	}
	if c.base <= 0 {
		c.base = defaultRetryBaseDelay
	}
	if c.ceil <= 0 {
		c.ceil = defaultRetryMaxDelay
	}
	if c.jitterRatio < 0 || c.jitterRatio > 1 {
		c.jitterRatio = defaultRetryJitterRatio
	}
}

// RetryExhaustedError 退避重试耗尽错误（llm#209）：所有 attempts 都失败且
// 末次失败仍被判可重试。
//
// Unwrap 保留末个原始错误链（errors.Is/errors.As 可穿透）；Retryable()
// 实现宿主错误分类器（如 guardx/toolfail 的 RetryableReporter）的鸭子契约——
// 耗尽本身是瞬态失败（通常交上层降级链/节点级重试处置），不是永久错误。
type RetryExhaustedError struct {
	// Attempts 总物理尝试数（含首次）。
	Attempts int
	// Last 末次物理失败（Unwrap 返回它）。
	Last error
}

func (e *RetryExhaustedError) Error() string {
	if e == nil {
		return "llm: 限流退避重试耗尽"
	}
	if e.Attempts > 0 {
		return fmt.Sprintf("llm: 重试 %d 次后仍失败（共 %d 次尝试）: %v", e.Attempts-1, e.Attempts, e.Last)
	}
	return fmt.Sprintf("llm: 限流退避重试耗尽: %v", e.Last)
}

// Unwrap 支持 errors.Is / errors.As 穿透到末个原始错误。
func (e *RetryExhaustedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Last
}

// Retryable 自报瞬态。nil 接收者返回 false 且不解引用（guardx/toolfail 的
// RetryableReporter 契约：分类器会对错误链上每一环直接调本方法）。
func (e *RetryExhaustedError) Retryable() bool { return e != nil }

// 编译期断言：耗尽错误满足宿主分类器的鸭子契约。
type retryableReporter interface{ Retryable() bool }

var _ retryableReporter = (*RetryExhaustedError)(nil)

// RateLimitRetryModel 模型级限流退避装饰器（构建后只读，并发安全：无互斥状态）。
type RateLimitRetryModel struct {
	inner  einomodel.BaseChatModel
	cfg    rateLimitRetryConfig
	jitter mathx.Unstable
}

// 编译期断言：ADK/ReAct 绑工具经 ToolCallingChatModel.WithTools，装饰器必须
// 可派生（派生实例沿用同一退避配置，对齐 breaker/governor 装饰器家族）。
var _ einomodel.ToolCallingChatModel = (*RateLimitRetryModel)(nil)

// IsCallbacksEnabled 实现 eino components.Checker（oagentkit/llm#86）：转发
// 内层模型的判定——装饰器自身不发回调，不透传时 compose 会在节点外再注入
// 一轮回调，一次调用产出两条 usage 记录（预算/成本双计）。
func (m *RateLimitRetryModel) IsCallbacksEnabled() bool {
	return components.IsCallbacksEnabled(m.inner)
}

var _ components.Checker = (*RateLimitRetryModel)(nil)

// WithRateLimitRetry 给模型挂 429 退避装饰（RawModel 直驱路径一行套上）：
//
//	m := llm.WithRateLimitRetry(client.RawModel(),
//	    llm.WithRetryAttempts(5), llm.WithRetryJitterRatio(0.25))
//
// inner 为 nil（含包装在接口里的 typed-nil，与 Client.RawModel / FailoverModel /
// meteredModel 同一 isNilModel 判据，llm#310）时原样返回 nil。缺省曲线 =
// bianque 生产实证形态（5 次尝试、2s 基准、32s 封顶、0.25 单边向上抖动）；
// Retry-After 服务端建议经合理性钳制后优先采信（仅限流失败采信，与
// Client.generateRetry 同门控）。
func WithRateLimitRetry(inner einomodel.BaseChatModel, opts ...RateLimitRetryOption) einomodel.BaseChatModel {
	if isNilModel(inner) {
		return nil
	}
	cfg := rateLimitRetryConfig{jitterRatio: -1}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	cfg.fillDefaults()
	return &RateLimitRetryModel{
		inner:  inner,
		cfg:    cfg,
		jitter: mathx.NewUnstable(cfg.jitterRatio),
	}
}

// WithTools 工具绑定透传：绑定产物保持退避装饰（派生实例沿用同一配置，
// 与 Fit/Continue/Rate 同纪律）。内层不支持绑定时报错而非静默丢绑定。
func (m *RateLimitRetryModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	tc, ok := m.inner.(einomodel.ToolCallingChatModel)
	if !ok {
		return nil, errors.New("llm: 限流退避装饰的内层模型不支持工具绑定（ToolCallingChatModel）")
	}
	nb, err := tc.WithTools(tools)
	if err != nil {
		return nil, fmt.Errorf("llm: 限流退避装饰的内层模型绑定工具失败: %w", err)
	}
	return &RateLimitRetryModel{inner: nb, cfg: m.cfg, jitter: m.jitter}, nil
}

// Generate 429 退避重试：限流失败按指数曲线等待后重放同一次请求；非限流
// 失败原样上抛；ctx 取消立即让位。Retry-After sink 由 retryRateLimitCall
// 每轮物理调用前注入（llm#192）。
func (m *RateLimitRetryModel) Generate(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.Message, error) {
	return retryRateLimitCall(ctx, m, func(ctx context.Context) (*schema.Message, error) {
		return m.inner.Generate(ctx, input, opts...)
	})
}

// Stream 建流前的 429 同样退避重试；流一旦建立即原样交还（不触碰流生命周期）。
func (m *RateLimitRetryModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	return retryRateLimitCall(ctx, m, func(ctx context.Context) (*schema.StreamReader[*schema.Message], error) {
		return m.inner.Stream(ctx, input, opts...)
	})
}

// backoffCurve 装饰器的退避曲线（限流档固定）。
//
// 曲线实现下沉在 port.BackoffCurve（llm#263：不依赖 eino 的位置，根包 Client、
// 本装饰器与窄接口链 port.Chain 共用同一份）——本方法只做组装。
//
// 地板：缺省 port.RateLimitFloor（曲线内部再以封顶 ceil 收口 = min(5s, ceil)，
// 与搬家前逐字等价，存量等待序列不变）；WithRetryMinDelay 可换档或关地板
// （llm#267）。
//
// 错误侧 Retry-After 回落：缺省关（存量序列逐字节不变），
// WithRetryAfterFallback 显式开启——裸模型消费方的建议在错误链里，不在 sink 里。
func (m *RateLimitRetryModel) backoffCurve() port.BackoffCurve {
	minDelay := port.RateLimitFloor
	if m.cfg.minDelaySet {
		minDelay = m.cfg.minDelay
	}
	return port.BackoffCurve{
		Base:                m.cfg.base,
		Ceil:                m.cfg.ceil,
		MinDelay:            minDelay,
		IsRateLimit:         true,
		Jitter:              m.jitter,
		RetryAfterFromError: m.cfg.retryAfterFallback,
	}
}

// retryRateLimitCall 退避重试骨架（Generate/Stream 共用，泛型收口两类返回值，
// 成功拍直接返回真结果不重放）：attempt 1..attempts 执行 try；失败分类——
// 非可重试（缺省谓词 = 限流判定）/ctx 取消立即上抛；可重试失败按同源退避曲线
// （waitBackoffGap，含 Retry-After 取舍）等待后重试。耗尽返回
// *RetryExhaustedError（Unwrap 保留末个原始错误链），并先触发 OnExhausted
// 一次；OnRetry 在每轮等待结束后、物理调用发起前触发（llm#209）。
//
// Retry-After sink 每轮物理调用前注入全新实例（llm#192）：hint 的生命周期 =
// 单次失败。此前 sink 在环上游注入一次、整环复用——上一轮 429 带的
// Retry-After（如 300s）在下一轮「不带该头的 429」上仍被采信，本地曲线（4s
// 级）被陈旧整段窗口盖过，最坏单次 Generate 卡满 Σhint（仅 ctx 可打断）。
func retryRateLimitCall[T any](ctx context.Context, m *RateLimitRetryModel, try func(ctx context.Context) (T, error)) (T, error) {
	var lastErr error
	attemptCtx := ctx
	retryable := m.cfg.retryPredicate
	if retryable == nil {
		retryable = IsRateLimitError // 缺省判定面与引入钩子/谓词之前逐字一致
	}
	for attempt := 1; attempt <= m.cfg.attempts; attempt++ {
		if attempt > 1 {
			// 首拍等待 = base（与 Client.generateRetry 的 0 基 attempt 曲线同源：
			// waitBackoffGap 的 attempt 参数即 backoffDelay 的 1 基拍号）。
			// attemptCtx 是上一轮物理调用的 sink——只采信本次失败产生的建议
			if err := m.backoffCurve().Wait(attemptCtx, attempt-1, lastErr); err != nil {
				var zero T
				return zero, err // ctx 取消原样上抛（不触发 OnRetry——没有发生重试）
			}
			// 等待已结束、下一次物理调用尚未发起：此刻才是「确实重试了」的
			// 可观测时点（llm#209）。
			if m.cfg.onRetry != nil {
				m.cfg.onRetry(attempt, lastErr)
			}
		}
		attemptCtx = WithRetryAfterSink(ctx)
		out, err := try(attemptCtx)
		if err == nil {
			return out, nil
		}
		if ctx.Err() != nil {
			var zero T
			return zero, ctx.Err() // 调用方中止：结果未知，不再烧后续尝试
		}
		if !retryable(err) {
			var zero T
			return zero, err // 非可重试失败不归本装饰器管
		}
		lastErr = err
	}
	if m.cfg.onExhausted != nil {
		m.cfg.onExhausted(m.cfg.attempts, lastErr)
	}
	var zero T
	return zero, &RetryExhaustedError{Attempts: m.cfg.attempts, Last: lastErr}
}
