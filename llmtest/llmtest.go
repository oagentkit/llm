// Package llmtest eino ChatModel/Provider 的脚本化测试桩——llm/reflection/router
// 等包的测试共用（此前四份手写桩已漂移出两种耗尽语义与多种记录口径）。
// 只进测试二进制，不进任何生产依赖图。
//
// 生命周期: Experimental——测试桩面未过一个 minor 无 breaking 窗口
// （api-compat.md 晋级条件一），初值如实记为不承诺兼容。
package llmtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// Resp 单次调用的脚本条目（Generate 与 Stream 共按序消费，两路都按本条目
// 填 ResponseMeta——单源 respMetaOf，防两路漂移）。
type Resp struct {
	Content      string // 响应文本（Err 非空时忽略）
	Err          error  // 非空时本次调用返回该错误
	FinishReason string // 非空时填入 ResponseMeta（截断重试等场景断言用）
	// Prompt/Completion 任一非零时填入 ResponseMeta.Usage（真实 usage 记账断言用）。
	Prompt     int
	Completion int
	// ToolCalls 附带的工具调用（tool-calling 协议桩：adk planexecute 的
	// plan/respond 工具调用形态）。
	ToolCalls []schema.ToolCall
	// Delay 本次调用先延迟再出结果（llm#259）。**零值 = 不延迟**——零值语义
	// 与「不注入」同义，既有脚本零改动（与 errAt 同款零值陷阱的防护：零值
	// 绝不携带额外副作用）。
	// 延迟期间 ctx 取消/超时 → 本次调用以 ctx 错误收场（不等满延迟）——
	// 超时/慢响应路径因此可确定性测试，不必裸 sleep。
	Delay time.Duration
	// Deltas 流式增量分段（llm#258）：非空时 Stream 逐段吐出该分段；
	// 空 = 单块流（Content 整块，既有行为不变）。
	Deltas []string
	// ErrAfter 流式中途错误位（llm#258）：Deltas 非空且 ErrAfter > 0 时，
	// 吐完前 ErrAfter 段增量后以 Err 作为**终态错误**终止流（已吐出的增量
	// 对消费方可见）。0 = 不注入中途错误（Err 仍是整次调用的失败）。
	ErrAfter int
}

// ToolCall 便捷构造单工具调用条目（name/arguments JSON）。
func ToolCall(name, arguments string) []schema.ToolCall {
	return []schema.ToolCall{{
		ID:       "call_" + name,
		Type:     "function",
		Function: schema.FunctionCall{Name: name, Arguments: arguments},
	}}
}

// Model 脚本化 BaseChatModel 测试桩（并发安全）。
//
//   - Script 按调用序消费；RepeatLast=true 时耗尽后重复末条（重试/降级链测试：
//     持续错误才能触发切换），false 时耗尽报错（防桩被多调——脚本写漏立即可见）；
//   - FirstInput/LastInput 记录每次 Generate 的首/末消息文本（提示词断言用）；
//   - StreamContent 非空时 Stream 返回该内容的单块流（优先于脚本，**不取脚本
//     条目**——llm#196：脚本序只由真正取脚本的调用推进，此前以 Calls 为脚本
//     下标，捷径推进 Calls 会把脚本序号凭空推进一格，随后的 Generate 取到
//     错位条目）；空则回落到脚本条目——Generate/Stream 共享同一脚本序；
//   - Calls 为 Generate+Stream 总调用数（含脚本耗尽/空脚本那几次报错的调用——
//     与耗尽错误里的「第 N 次调用」同源，报的是真实调用序）。
type Model struct {
	mu sync.Mutex

	Script     []Resp
	RepeatLast bool
	// StreamContent Stream 路径的单块内容：非空时优先于脚本（不消费脚本条目），
	// 空 = 按脚本条目出流。
	StreamContent string

	// 断言面（测试读取）。
	FirstInput string   // 最近一次 Generate 的首条消息文本
	LastInput  string   // 最近一次 Generate 的末条消息文本
	Inputs     []string // 每次 Generate 的末条消息文本（调用序历史）
	// Heads 每次调用的首条消息文本（首条通常是 system 提示词——按调用序断言用）。
	Heads []string
	// Flats 每次调用的全部消息按 "role:content" 扁平拼接（多 system 消息共存的
	// 提示词组装断言用）。
	Flats []string
	Calls int

	// scriptIdx 已消费的脚本条目数（llm#196）：与 Calls 解耦——StreamContent
	// 恒定内容流不取脚本条目，脚本序只由真正取脚本的调用推进；混合形态
	// （Script + StreamContent 同置）下「脚本写漏立即可见」的耗尽保护不失效。
	scriptIdx int
}

// Generate 按 Script 依次响应。
func (m *Model) Generate(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	if len(in) > 0 {
		m.FirstInput = in[0].Content
		m.LastInput = in[len(in)-1].Content
		m.Inputs = append(m.Inputs, m.LastInput)
		m.Heads = append(m.Heads, in[0].Content)
		m.Flats = append(m.Flats, flatMsgs(in))
	}
	resp, err := m.next()
	// 锁在取到脚本条目后即释放：延迟注入在锁外（llm#259）——延迟期不占桩的
	// 互斥锁，并发调用各等各的延迟，不会把桩串行化成一条队列。
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := sleepCtx(ctx, resp.Delay); err != nil {
		return nil, err
	}
	if resp.Err != nil {
		return nil, resp.Err
	}
	out := &schema.Message{Role: schema.Assistant, Content: resp.Content, ToolCalls: resp.ToolCalls,
		ResponseMeta: respMetaOf(resp)}
	return out, nil
}

// respMetaOf 按脚本条目构造 ResponseMeta（Generate 与 Stream 的单源——
// oagentkit/llm#166：此前 Stream 完全不填，同一 Resp 条目走 Stream 的
// usage/finish_reason 恒为 nil，mock 与真实 provider 契约分叉）。
func respMetaOf(resp Resp) *schema.ResponseMeta {
	// Prompt/Completion 任一非零即落 Usage（oagentkit/llm#167A：此前判据只看
	// Prompt，只给 Completion 的条目整份 ResponseMeta 都不生成、连 FinishReason
	// 也一并丢——与「Prompt/Completion 非零时填入」的字段文档相悖）。
	if resp.FinishReason == "" && resp.Prompt == 0 && resp.Completion == 0 {
		return nil
	}
	meta := &schema.ResponseMeta{FinishReason: resp.FinishReason}
	if resp.Prompt > 0 || resp.Completion > 0 {
		meta.Usage = &schema.TokenUsage{
			PromptTokens: resp.Prompt, CompletionTokens: resp.Completion,
			TotalTokens: resp.Prompt + resp.Completion,
		}
	}
	return meta
}

// Stream 按同一脚本响应（Generate/Stream 共享调用序）：条目带 ToolCalls 时
// 发带工具调用的消息，否则发 Content；ResponseMeta 与 Generate 同源填充。
// StreamContent 非空时优先恒定内容（简洁的单内容流场景），空则回落到脚本条目。
func (m *Model) Stream(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	// 与 Generate 同口径记录输入（提示词断言用——adk 部分路径走 Stream）
	if len(in) > 0 {
		m.FirstInput = in[0].Content
		m.LastInput = in[len(in)-1].Content
		m.Inputs = append(m.Inputs, m.LastInput)
		m.Heads = append(m.Heads, in[0].Content)
		m.Flats = append(m.Flats, flatMsgs(in))
	}
	if m.StreamContent != "" {
		// 恒定内容流不取脚本条目（llm#196）：只递增 Calls（真实调用序），脚本
		// 序号由 next() 的 scriptIdx 独立推进——此前复用 Calls 作脚本下标，
		// 捷径把序号凭空推进一格，随后 Generate 取到错位条目，耗尽保护失效。
		m.Calls++
		m.mu.Unlock()
		return msgStream(&schema.Message{Role: schema.Assistant, Content: m.StreamContent}), nil
	}
	resp, err := m.next()
	m.mu.Unlock() // 延迟注入在锁外（同 Generate 的口径）
	if err != nil {
		return nil, err
	}
	if err := sleepCtx(ctx, resp.Delay); err != nil {
		return nil, err
	}
	// 中途错误位只在「分段流 + ErrAfter>0」时成立——此时 Err 是流的终态错误，
	// 不是整次调用的失败（建流前失败）。
	if resp.Err != nil && !midStreamErr(resp) {
		return nil, resp.Err
	}
	return respStream(resp), nil
}

// flatMsgs 消息序列扁平串（提示词组装断言用）。
func flatMsgs(in []*schema.Message) string {
	parts := make([]string, 0, len(in))
	for _, m := range in {
		parts = append(parts, string(m.Role)+":"+m.Content)
	}
	return strings.Join(parts, "\n")
}

// msgStream 单块消息流（llmtest 的流恒为单块：Pipe(1) 预填一帧后 Close——
// ToolModel 的 ToolTag 改写依赖这条不变量同步取帧，不需要转发 goroutine）。
func msgStream(msg *schema.Message) *schema.StreamReader[*schema.Message] {
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr
}

// midStreamErr 该条目是否是「流中途错误」形态（Deltas 分段 + ErrAfter>0）。
func midStreamErr(resp Resp) bool {
	return len(resp.Deltas) > 0 && resp.ErrAfter > 0
}

// respStream 按脚本条目构造流：Deltas 分段流（可选中途错误），否则单块流
// （与既有行为逐字一致）。
//
// 分段流容量取 len(Deltas)+1：预填帧数不超过容量 ⇒ 发送端不阻塞（不需要
// 转发 goroutine，ToolModel 的同步取帧不变量得以保留）。
func respStream(resp Resp) *schema.StreamReader[*schema.Message] {
	if len(resp.Deltas) == 0 {
		return msgStream(&schema.Message{
			Role:         schema.Assistant,
			Content:      resp.Content,
			ToolCalls:    resp.ToolCalls,
			ResponseMeta: respMetaOf(resp),
		})
	}
	sr, sw := schema.Pipe[*schema.Message](len(resp.Deltas) + 1)
	// ErrAfter 是「吐出多少段增量之后注入终态错误」——超出增量总长的部分
	// 视为「全部吐完后注入」（否则错误位永远落在循环外，终态错误发不出去）。
	limit := len(resp.Deltas)
	if resp.ErrAfter > 0 && resp.ErrAfter < limit {
		limit = resp.ErrAfter
	}
	for _, d := range resp.Deltas[:limit] {
		sw.Send(&schema.Message{Role: schema.Assistant, Content: d}, nil)
	}
	if resp.ErrAfter > 0 && resp.Err != nil {
		// 中途错误：已吐出的增量对消费方可见，错误在此终止流
		sw.Send(nil, resp.Err)
	}
	sw.Close()
	return sr
}

// msgsStream 多帧消息流（ToolModel 的 ToolTag 改写后重建用）：帧序不变，
// 末帧后可选携带一个终态错误（中途错误原样保留）。
func msgsStream(msgs []*schema.Message, err error) *schema.StreamReader[*schema.Message] {
	sr, sw := schema.Pipe[*schema.Message](len(msgs) + 1)
	for _, m := range msgs {
		sw.Send(m, nil)
	}
	if err != nil {
		sw.Send(nil, err)
	}
	sw.Close()
	return sr
}

// sleepCtx 可被 ctx 打断的延迟（llm#259）：零值立即返回；ctx 先到则返回
// ctx 错误（超时/慢响应路径的确定性注入点）。
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// next 取下一条脚本（内部已持锁）。每次真实调用（含空脚本/耗尽报错的那几次）
// 都在这里自增 Calls——让 Calls 与错误消息里的「第 N 次调用」同源反映真实
// 调用序（oagentkit/llm#167D：此前耗尽分支不自增、Calls 停在 len(Script)，
// 连续耗尽永远报同一个「第 2 次调用」）。
// 脚本位置用独立的 scriptIdx（llm#196）：只在真正取走一个条目时推进——
// StreamContent 捷径只递增不取条目，脚本序不再被凭空跳格。
func (m *Model) next() (Resp, error) {
	m.Calls++
	if len(m.Script) == 0 {
		return Resp{}, fmt.Errorf("llmtest: 脚本为空（第 %d 次调用）", m.Calls)
	}
	if m.scriptIdx >= len(m.Script) {
		if m.RepeatLast {
			return m.Script[len(m.Script)-1], nil
		}
		return Resp{}, fmt.Errorf("llmtest: 脚本耗尽（第 %d 次调用）", m.Calls)
	}
	resp := m.Script[m.scriptIdx]
	m.scriptIdx++
	return resp, nil
}

// ToolModel 带 WithTools 派生能力的桩（ADK 绑工具路径的降级语义测试用；
// Model 本身不实现 ToolCallingChatModel——不支持绑定的场景直接用 Model）。
type ToolModel struct {
	*Model
	// ToolTag WithTools 派生副本的 Content 后缀（区分派生前后的响应）：
	// 只在 WithTools 返回的派生副本上追加，父桩自身不加。
	// oagentkit/llm#167B：此前该字段只被原样复制、从未拼进 Content，
	// 设了也完全不起作用（死字段）。
	ToolTag string
	// derived 标记 WithTools 派生副本——ToolTag 只在派生副本上生效。
	derived bool
}

var _ model.ToolCallingChatModel = (*ToolModel)(nil)

// WithTools 返回带 ToolTag 标记的派生副本（脚本与状态共享父桩）。
func (t *ToolModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return &ToolModel{Model: t.Model, ToolTag: t.ToolTag, derived: true}, nil
}

// Generate 按共享脚本响应；派生副本在 Content 末尾追加 ToolTag。
func (t *ToolModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	out, err := t.Model.Generate(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	t.tagContent(out)
	return out, nil
}

// Stream 同 Generate 的 ToolTag 口径。分段流（llm#258）逐帧改写后重建——
// 此前只取首帧就 Close，后续增量被丢弃；中途错误原样保留在重建后的流末
// （已改写的帧对消费方可见，错误仍是终态错误）。
func (t *ToolModel) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, err := t.Model.Stream(ctx, in, opts...)
	if err != nil || !t.derived || t.ToolTag == "" {
		return sr, err
	}
	var (
		msgs []*schema.Message
		rerr error
	)
	for {
		msg, e := sr.Recv()
		if errors.Is(e, io.EOF) {
			break
		}
		if e != nil {
			rerr = e
			break
		}
		msgs = append(msgs, msg)
	}
	sr.Close()
	for _, msg := range msgs {
		t.tagContent(msg)
	}
	return msgsStream(msgs, rerr), nil
}

// tagContent 派生副本给响应 Content 追加 ToolTag（父桩 derived=false 原样透传）。
func (t *ToolModel) tagContent(msg *schema.Message) {
	if t.derived && t.ToolTag != "" && msg != nil {
		msg.Content += t.ToolTag
	}
}

// Provider llm.Provider 接口的测试实现（Resilient 降级链测试用）。
type Provider struct {
	// Label Name() 返回值（字段不能与接口方法 Name() 同名）。
	Label      string
	ModelValue model.BaseChatModel
	CtxTokens  int
	MaxOut     int
	// Costs CostPer1KTokens 返回值 [prompt, completion]。
	Costs [2]float64
	// Timeout AttemptTimeout 返回值（>0 时生效；Resilient 单次尝试限时测试用）。
	Timeout time.Duration
}

var _ interface {
	Name() string
	Model() model.BaseChatModel
	ModelName() string
	ContextTokens() int
	MaxOutputTokens() int
	CostPer1KTokens() (float64, float64)
} = (*Provider)(nil)

func (p *Provider) Name() string                        { return p.Label }
func (p *Provider) Model() model.BaseChatModel          { return p.ModelValue }
func (p *Provider) ModelName() string                   { return p.Label + "-model" }
func (p *Provider) ContextTokens() int                  { return p.CtxTokens }
func (p *Provider) MaxOutputTokens() int                { return p.MaxOut }
func (p *Provider) CostPer1KTokens() (float64, float64) { return p.Costs[0], p.Costs[1] }

// AttemptTimeout 可选能力（llm.timeoutProvider 接口；0=不限）。
func (p *Provider) AttemptTimeout() time.Duration { return p.Timeout }

// NewScriptedProvider 便捷构造：name + 脚本（耗尽重复末条——降级链测试依赖
// 持续错误触发切换），窗口 128k / 输出 4096 / 成本 0.001|0.002。
func NewScriptedProvider(name string, script ...Resp) *Provider {
	return &Provider{
		Label:      name,
		ModelValue: &Model{Script: script, RepeatLast: true},
		CtxTokens:  128_000,
		MaxOut:     4096,
		Costs:      [2]float64{0.001, 0.002},
	}
}
