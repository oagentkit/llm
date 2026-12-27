// 裸模型路径的计量包装器（预算计量失明的补位）。
//
// 缺陷背景：Client.RawModel() 交出的是**裸模型**，而记账只发生在
// Client.oneAttempt（Generate/GenerateJSON 路径）——ADK / ReAct agent 循环
// 直接驱动裸模型时，预算/用量/成本三套记账全部失明：Budget.Used() 恒为 0、
// Tracker 记零、Resilient 的**调用前**预算短路（Remaining() <= 0）对这条
// 路径永远不可能触发。仓纪律是「预算判定必须在调用前，不能事后扣减」——
// 此前这条路径连事后扣减都没有。
//
// 本文件把裸模型包成计量模型（meteredModel）：
//   - 调用前：预算判定——Remaining() <= 0 ⇒ 直接报错，**不调底层模型**；
//     口径与文案与 resilient.go 的链路前判定（walkChain/stepChain）逐字一致；
//   - 调用后：按物理尝试记账——成功记真实 usage（provider 没给 usage 时走
//     估算口径 estimateMsgTokens），失败记 prompt 侧估算并标 Partial；与
//     oneAttempt 的成功/失败互斥口径同纪律（同一笔物理调用只记一次）。
//
// # 遥测出口的归属（预算与遥测分开，llm#132/llm#266 同纪律）
//
// 计量层是**遥测出口之一**，与 callbacks 侧的 NewUsageHandler、宿主自装的
// agentrun.Config.OnUsage 可能指向同一笔物理调用。因此：
//   - 入参 ctx 已被标记「已由别处记账」（SkipCallbacksUsage / withClient
//     Accounting）⇒ 外部已记同一笔 ⇒ 本层**不发** Client 侧遥测
//     （OnUsage/OnUsageDetailed），但**照常扣预算**（预算是预算扣减，不是
//     遥测出口——与 usage.go「Budget 不在防重面」同口径）；
//   - 入参 ctx 未被标记 ⇒ 本层是记账方：发 Client 侧遥测，并给下游 ctx 打
//     标记（callbacks 侧的 NewUsageHandler 据此跳过同一笔，不双计）。
//
// # 流式路径的形态（为什么是「拉取式」而不是转发协程）
//
// eino 的 StreamWriter.Send **没有 ctx 面**（阻塞投递，只有「消费方已关」或
// 「投递成功」两条出路）。转发式实现（另起协程把源流帧搬进 Pipe）在消费方
// 既不读也不 Close 时，协程会永久滞留在 Send——且永不记账（探针实测：
// goroutine 泄漏 + used=0）。故本层取**拉取式**：消费方 Recv 直接驱动源流
// （schema.StreamReaderWithConvert），全程无转发协程 ⇒ 无滞留；收尾记账由
// 三条互斥路径承担：
//   - 消费方读到 EOF → 成功面（末帧 usage 优先，缺 usage 走估算）；
//   - 源流终态错误 → 失败面（prompt 侧估算、completion 记 0、标 Partial）；
//   - ctx 取消（context.AfterFunc 兜底，消费方既不读也不 Close 的情形）→
//     失败面。AfterFunc 在 ctx 结束前不占常驻协程。
//
// 源流的 Close 归消费方（eino 契约：reader 恰好 Close 一次）——本层不代关，
// 免得消费方随后 Close 时撞 double-close panic（eino 的 Close 不幂等）。
package llm

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/cloudwego/eino/components"
	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// RawModelStage 裸模型路径的 stage 标签（计量记录与降级观测共用）。
//
// 裸模型路径（RawModel 直驱）的记账与降级观测都打这个标签——宿主可据此把
// 「agent 循环里的裸模型花销」与「Generate/GenerateJSON 路径的花销」分开归因。
const RawModelStage = "raw_model"

// meteredModel 裸模型路径的计量装饰器（eino BaseChatModel 形态）。
//
// 无可变状态（记账出口所在的 Client/Budget 自身并发安全），可跨任务共享。
type meteredModel struct {
	inner  einomodel.BaseChatModel
	client *Client
	stage  string
}

// 编译期断言：ADK/ReAct 绑工具经 ToolCallingChatModel.WithTools，计量装饰器
// 必须可派生（否则 FailoverModel.WithTools 直接报「不支持工具绑定」——裸模型
// 路径的 ADK 工具循环会当场断掉）。
var (
	_ einomodel.BaseChatModel        = (*meteredModel)(nil)
	_ einomodel.ToolCallingChatModel = (*meteredModel)(nil)
	_ components.Checker             = (*meteredModel)(nil)
)

// newMeteredModel 把 inner 包成计量模型（记账出口 = c）。
//
// inner 若已是计量模型则取其内层裸模型——同一笔物理调用只允许一层计量
// （防宿主把已计量的模型再塞回 Provider/Client 形成双计）。
func newMeteredModel(inner einomodel.BaseChatModel, c *Client, stage string) *meteredModel {
	return &meteredModel{inner: unwrapMetered(inner), client: c, stage: stage}
}

// unwrapMetered 剥掉计量包装层，取最内层的裸模型。
func unwrapMetered(m einomodel.BaseChatModel) einomodel.BaseChatModel {
	for {
		mm, ok := m.(*meteredModel)
		if !ok {
			return m
		}
		m = mm.inner
	}
}

// IsCallbacksEnabled 实现 eino components.Checker（oagentkit/llm#86）：转发
// 内层模型的判定——计量装饰器自身不发回调，不透传时 compose 会在节点外再
// 注入一轮 OnEnd，一次调用产出两条 usage 记录（预算/成本双计）。
func (m *meteredModel) IsCallbacksEnabled() bool {
	return components.IsCallbacksEnabled(m.inner)
}

// Generate 调用前做预算判定 → 调底层模型 → 按物理尝试记账。
//
// 判定不过时**不调底层模型**（预算纪律：判定必须在调用前，事后扣减等于
// 没有预算）；失败面走 accountFailed（prompt 侧估算、completion 记 0、
// 标 Partial），成功面走 account（真实 usage 优先，缺 usage 走估算）——
// 两条路径互斥，同一笔物理调用只记一次（与 oneAttempt 同纪律）。
func (m *meteredModel) Generate(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.Message, error) {
	if err := m.budgetGate(); err != nil {
		return nil, err
	}
	if isNilModel(m.inner) {
		return nil, fmt.Errorf("llm: %s 计量模型的内层模型为 nil", m.stage)
	}
	telemetry := m.emitTelemetry(ctx)
	out, err := m.inner.Generate(m.markAccounted(ctx, telemetry), input, opts...)
	if err != nil {
		// 失败面记账（llm#191 同口径）：请求已发出（provider 大概率已受理
		// 计费）却零记账，会让预算短路对失败面失效。
		m.client.accountFailedTokens(m.stage, input, telemetry)
		return nil, err
	}
	m.client.accountTokens(m.stage, input, out, telemetry)
	return out, nil
}

// Stream 调用前做预算判定 → 建流 → 流收尾处记账。
//
// 建流前失败（请求已发出）走 accountFailed；建流成功后由流包装在收尾处
// 记账（成功面/失败面，形态与理由见文件头）。
func (m *meteredModel) Stream(ctx context.Context, input []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	if err := m.budgetGate(); err != nil {
		return nil, err
	}
	if isNilModel(m.inner) {
		return nil, fmt.Errorf("llm: %s 计量模型的内层模型为 nil", m.stage)
	}
	telemetry := m.emitTelemetry(ctx)
	src, err := m.inner.Stream(m.markAccounted(ctx, telemetry), input, opts...)
	if err != nil {
		// 建流前失败：请求已发出（provider 大概率已受理计费）→ 失败面记账。
		m.client.accountFailedTokens(m.stage, input, telemetry)
		return nil, err
	}
	return m.forwardStream(ctx, src, input, telemetry), nil
}

// emitTelemetry 本次调用是否由本层发 Client 侧遥测出口（OnUsage/
// OnUsageDetailed）。
//
// 判据（与 usage.go 的防重面同一枚 ctx 标记）：
//   - 入参 ctx 已被标记「已由别处记账」⇒ 外部已记同一笔 ⇒ 本层不发遥测
//     （否则同一笔记两次）；预算照常扣（预算不归防重面）；
//   - 未标记 ⇒ 本层是记账方，发遥测并给下游 ctx 打标记（callbacks 侧据此
//     跳过同一笔）。
//
// 只配 Budget（无遥测出口）⇒ 不发也不打标：打标会让 callbacks 侧的用量
// 遥测被预算静默吞掉（与 generateRetry 同口径）。
func (m *meteredModel) emitTelemetry(ctx context.Context) bool {
	if m.client.OnUsage == nil && m.client.OnUsageDetailed == nil {
		return false
	}
	return !usageAccounted(ctx)
}

// markAccounted 给下游 ctx 打「已由别处记账」标记（本层是记账方时）——
// callbacks 侧的 NewUsageHandler 见到标记即跳过发射（与 generateRetry 同纪律）。
func (m *meteredModel) markAccounted(ctx context.Context, telemetry bool) context.Context {
	if !telemetry {
		return ctx
	}
	return withClientAccounting(ctx)
}

// budgetGate 调用前预算判定（口径与文案与 resilient.go 的链路前判定逐字一致）。
//
// Remaining() <= 0 ⇒ 预算耗尽 ⇒ 返回错误，调用方不得再调底层模型。
func (m *meteredModel) budgetGate() error {
	b := m.client.Budget
	if isNilValue(b) {
		return nil
	}
	if b.Remaining() <= 0 {
		return budgetExhausted(m.stage, b.Used())
	}
	return nil
}

// forwardStream 流包装 + 收尾记账（**拉取式**：无转发协程）。
//
// 收尾三态（互斥，同一笔物理调用只记一次）：
//   - 消费方读到 EOF → 成功面记账：末帧携带的 usage 优先（eino-ext 流式恒
//     IncludeUsage，usage 物化为带 ResponseMeta 的尾帧）；provider 没给 usage
//     时按 estimateMsgTokens 估算（与 account 的估算分支同源）；
//   - 源流终态错误 → 失败面记账（prompt 侧估算、completion 记 0、标 Partial）；
//   - ctx 取消（context.AfterFunc 兜底：消费方既不读也不 Close 时，流永不
//     收尾）→ 失败面记账。AfterFunc 在 ctx 结束前不占常驻协程 ⇒ 无滞留。
//
// 消费方中途放弃（Close 后不读完）：记账落在 ctx 结束那一刻（AfterFunc）——
// 请求已发出、provider 大概率已计费，**不许静默不记**。
func (m *meteredModel) forwardStream(ctx context.Context, src *schema.StreamReader[*schema.Message], input []*schema.Message, telemetry bool) *schema.StreamReader[*schema.Message] {
	var (
		once   sync.Once
		finish string
	)
	var (
		content   strings.Builder
		usage     *schema.TokenUsage
		toolCalls []schema.ToolCall
		// partTexts 三组多模态文本部件的文本汇总（估算字段面；合成消息用
		// AssistantGenMultiContent 承载，estimateMsgTokens 对各组文本部件同口径）。
		partTexts []schema.MessageOutputPart
	)
	accountSuccess := func() {
		once.Do(func() {
			outMsg := &schema.Message{
				Role:                     schema.Assistant,
				Content:                  content.String(),
				AssistantGenMultiContent: partTexts,
				ResponseMeta: &schema.ResponseMeta{
					Usage:        usage,
					FinishReason: finish,
				},
			}
			if len(toolCalls) > 0 {
				// 流式工具调用参数分片按 eino 合并口径合成（同 Index 拼接参数、
				// 无 Index 的帧保持独立）——合成出账消息须带 ToolCalls，估算单源
				// estimateMsgTokens 才会把工具名 + 参数 JSON 计入 completion
				// （llm#309：此前只搬 Content，tool-heavy 流式会话系统性漏计）。
				if merged, err := schema.ConcatMessages([]*schema.Message{{
					Role:      schema.Assistant,
					ToolCalls: toolCalls,
				}}); err == nil && merged != nil {
					outMsg.ToolCalls = merged.ToolCalls
				} else {
					outMsg.ToolCalls = toolCalls // 分片元数据冲突时退回原片累加，估算照计
				}
			}
			m.client.accountTokens(m.stage, input, outMsg, telemetry)
		})
	}
	accountFailure := func() {
		once.Do(func() {
			m.client.accountFailedTokens(m.stage, input, telemetry)
		})
	}
	out := schema.StreamReaderWithConvert(src,
		func(chunk *schema.Message) (*schema.Message, error) {
			if chunk != nil {
				content.WriteString(chunk.Content)
				if len(chunk.ToolCalls) > 0 {
					toolCalls = append(toolCalls, chunk.ToolCalls...)
				}
				// 三组多模态字段的文本部件同样累计（estimateMsgTokens 字段面，
				// llm#309）：非文本部件（图片/音频）本地不计，由 provider usage 兜底。
				for _, p := range chunk.MultiContent {
					if p.Text != "" {
						partTexts = append(partTexts, schema.MessageOutputPart{Type: schema.ChatMessagePartTypeText, Text: p.Text})
					}
				}
				for _, p := range chunk.UserInputMultiContent {
					if p.Text != "" {
						partTexts = append(partTexts, schema.MessageOutputPart{Type: schema.ChatMessagePartTypeText, Text: p.Text})
					}
				}
				for _, p := range chunk.AssistantGenMultiContent {
					if p.Text != "" {
						partTexts = append(partTexts, schema.MessageOutputPart{Type: schema.ChatMessagePartTypeText, Text: p.Text})
					}
				}
				if chunk.ResponseMeta != nil {
					if chunk.ResponseMeta.Usage != nil {
						usage = chunk.ResponseMeta.Usage
					}
					if chunk.ResponseMeta.FinishReason != "" {
						finish = chunk.ResponseMeta.FinishReason
					}
				}
			}
			return chunk, nil
		},
		// EOF：成功面（消费方读到底）。
		schema.WithOnEOF(func() (any, error) {
			accountSuccess()
			return nil, io.EOF
		}),
		// 源流终态错误：失败面（错误原样交出，不改写消费方看到的失败）。
		schema.WithErrWrapper(func(err error) error {
			accountFailure()
			return err
		}),
	)
	// ctx 取消兜底：消费方既不读也不 Close ⇒ 流永不收尾（EOF/错误都不来），
	// 记账会永远缺席。按失败面记 prompt 侧（请求已发出，provider 大概率已
	// 计费）。AfterFunc 在 ctx 结束前不占协程（不产生滞留——转发协程的滞留
	// 正是本层要消的）。
	context.AfterFunc(ctx, accountFailure)
	return out
}

// WithTools 工具绑定透传：绑定产物再包一层计量模型——ReAct 绑工具后计量不失效。
// 内层不支持绑定时报错而非静默丢绑定（与 breaker/governor 装饰器家族同纪律）。
func (m *meteredModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	tc, ok := m.inner.(einomodel.ToolCallingChatModel)
	if !ok {
		return nil, fmt.Errorf("llm: 计量模型的内层模型不支持工具绑定（ToolCallingChatModel）")
	}
	nb, err := tc.WithTools(tools)
	if err != nil {
		return nil, fmt.Errorf("llm: 计量模型的内层模型绑定工具失败: %w", err)
	}
	// 派生实例沿用同一记账出口与 stage（逐字段构造：Client 内含互斥字段不可拷贝）。
	return &meteredModel{inner: nb, client: m.client, stage: m.stage}, nil
}
