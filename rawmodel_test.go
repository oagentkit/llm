package llm

// 裸模型路径的计量回归（预算计量失明）。
//
// 缺陷：Client.RawModel() 交出的是裸模型，记账只发生在 Client.oneAttempt
// （Generate/GenerateJSON 路径）——ADK/ReAct agent 循环直接驱动裸模型时，
// Budget.Used() 恒为 0、Tracker 记零，Resilient 的调用前预算短路对这条路径
// 永远不可能触发。
//
// 本文件的判据刻意只用**修复前就存在**的符号（NewClient/NewBudget/llmtest/
// estimateMsgTokens/UsageRecord/usageAccounted…）——同一份判据指向修复前的
// 实现必须判红（见交付报告的「有牙齿」证据：旧实现下 12 条判据全红）。
//
// stage 标签用字面量 "raw_model"（而非常量 RawModelStage）——常量是本次
// 新增的符号，用字面量才能让本文件在旧实现下编译通过并按行为判红。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm/llmtest"
)

// rawModelStageLabel 裸模型路径的 stage 标签（字面量，见文件头说明）。
const rawModelStageLabel = "raw_model"

// ---------- 判据①：RawModel().Generate 按真实 usage 记账 ----------

func TestRawModelGenerateAccountsRealUsage(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 100, Completion: 50},
	}}
	budget := NewBudget(1000)
	c := NewClient(m, "test-model", budget)

	out, err := c.RawModel().Generate(context.Background(), msgs("hi"))
	if err != nil {
		t.Fatalf("裸模型调用应成功: %v", err)
	}
	if out.Content != "ok" {
		t.Fatalf("Content = %q", out.Content)
	}
	if got := budget.Used(); got != 150 {
		t.Fatalf("预算应记真实 usage 150，实际 %d", got)
	}
	if got := c.UsedTokens(); got != 150 {
		t.Fatalf("UsedTokens = %d，应为 150", got)
	}
}

// ---------- 判据②：provider 没给 usage 时按估算记 ----------

func TestRawModelGenerateEstimatesWhenNoUsage(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "你好，世界"}}}
	budget := NewBudget(1000)
	c := NewClient(m, "test-model", budget)

	in := msgs("hi")
	out, err := c.RawModel().Generate(context.Background(), in)
	if err != nil {
		t.Fatalf("裸模型调用应成功: %v", err)
	}
	// 估算口径与 Client.account 的估算分支同源（estimateMsgTokens）。
	want := estimateMsgTokens(in) + estimateMsgTokens([]*schema.Message{out})
	if want <= 0 {
		t.Fatalf("估算口径应产出正数，实际 %d", want)
	}
	if got := budget.Used(); got != want {
		t.Fatalf("预算应按估算记 %d，实际 %d", want, got)
	}
}

// ---------- 判据③：失败路径走 accountFailed（prompt 侧估算 + Partial） ----------

func TestRawModelGenerateFailureAccountsFailed(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Err: errors.New("boom")}}}
	budget := NewBudget(1000)
	var recs []UsageRecord
	c := NewClient(m, "test-model", budget)
	c.OnUsageDetailed = func(stage string, rec UsageRecord) { recs = append(recs, rec) }

	in := msgs("hi")
	if _, err := c.RawModel().Generate(context.Background(), in); err == nil {
		t.Fatal("失败应原样上抛")
	}
	if len(recs) != 1 {
		t.Fatalf("失败面应记一次，实际 %d 条", len(recs))
	}
	rec := recs[0]
	if !rec.Partial {
		t.Fatal("失败面记录应标 Partial")
	}
	if rec.CompletionTokens != 0 {
		t.Fatalf("失败面 completion 应记 0，实际 %d", rec.CompletionTokens)
	}
	if rec.PromptTokens != estimateMsgTokens(in) {
		t.Fatalf("失败面 prompt 应按估算记 %d，实际 %d", estimateMsgTokens(in), rec.PromptTokens)
	}
	if rec.Model != "test-model" {
		t.Fatalf("记录模型名 = %q", rec.Model)
	}
	if got := budget.Used(); got != estimateMsgTokens(in) {
		t.Fatalf("预算应记 %d，实际 %d", estimateMsgTokens(in), got)
	}
}

// ---------- 判据④：预算耗尽时直接报错，底层模型一次都不被调用 ----------

func TestRawModelBudgetExhaustedBlocksCall(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 10, Completion: 5},
	}}
	budget := NewBudget(100)
	budget.Add(100) // 预算耗尽
	c := NewClient(m, "test-model", budget)

	_, err := c.RawModel().Generate(context.Background(), msgs("hi"))
	if err == nil {
		t.Fatal("预算耗尽应报错")
	}
	if !strings.Contains(err.Error(), "预算已耗尽") {
		t.Fatalf("错误文案应含「预算已耗尽」，实际: %v", err)
	}
	if !strings.Contains(err.Error(), rawModelStageLabel) {
		t.Fatalf("错误文案应带 stage 标签 %q，实际: %v", rawModelStageLabel, err)
	}
	// 逐字一致（与 resilient.go 的链路前判定同格式：阶段 + 已用 token）。
	want := fmt.Sprintf("llm: %s 任务 token 预算已耗尽（%d）", rawModelStageLabel, budget.Used())
	if err.Error() != want {
		t.Fatalf("错误文案应逐字等于 %q，实际 %q", want, err.Error())
	}
	if m.Calls != 0 {
		t.Fatalf("预算耗尽时底层模型一次都不该被调用，实际调了 %d 次", m.Calls)
	}
	if got := budget.Used(); got != 100 {
		t.Fatalf("被拦下的调用不应新增消耗，实际 %d", got)
	}
}

// ---------- 判据⑤：降级链裸模型路径每次物理尝试各记一次账 ----------

func TestRawModelWithFailoverAccountsEachAttempt(t *testing.T) {
	primary := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Err: errors.New("primary down")}}}
	fallback := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "from-fallback", Prompt: 7, Completion: 3},
	}}
	chain := &FallbackChain{Providers: []Provider{
		&llmtest.Provider{Label: "p1", ModelValue: primary, CtxTokens: 128_000, MaxOut: 4096},
		&llmtest.Provider{Label: "p2", ModelValue: fallback, CtxTokens: 128_000, MaxOut: 4096},
	}}
	r, err := NewResilient(chain, ResilientConfig{BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	budget := NewBudget(10_000)
	r.Budget = budget
	type usageRec struct {
		model, stage string
		prompt       int
		completion   int
	}
	var usages []usageRec
	r.OnUsage = func(model, stage string, prompt, completion int) {
		usages = append(usages, usageRec{model, stage, prompt, completion})
	}

	in := msgs("hi")
	out, err := r.RawModelWithFailover().Generate(context.Background(), in)
	if err != nil {
		t.Fatalf("裸模型降级链调用应成功: %v", err)
	}
	if out.Content != "from-fallback" {
		t.Fatalf("应从备选模型取得结果: %q", out.Content)
	}
	// 失败的那一跳按失败面记（prompt 侧估算），成功那跳记真实 usage——两跳各一笔。
	want := estimateMsgTokens(in) + 7 + 3
	if got := budget.Used(); got != want {
		t.Fatalf("预算应记 %d（失败一跳估算 + 成功一跳真实 usage），实际 %d", want, got)
	}
	if len(usages) != 2 {
		t.Fatalf("两次物理尝试应各记一次账，实际 %d 条", len(usages))
	}
	if usages[0].completion != 0 || usages[0].prompt != estimateMsgTokens(in) {
		t.Fatalf("失败那跳应记 prompt 侧估算、completion 0: %+v", usages[0])
	}
	if usages[1].model != "p2-model" {
		t.Fatalf("成功那跳的模型名应跟实际执行的模型: %+v", usages[1])
	}
	if usages[1].stage != rawModelStageLabel {
		t.Fatalf("stage 应为 %q: %+v", rawModelStageLabel, usages[1])
	}
	if usages[1].prompt != 7 || usages[1].completion != 3 {
		t.Fatalf("成功那跳应记真实 usage 7/3: %+v", usages[1])
	}
}

// ---------- 补充：流式路径的记账 ----------

func TestRawModelStreamAccountsUsage(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "streamed", Prompt: 11, Completion: 5},
	}}
	budget := NewBudget(1000)
	c := NewClient(m, "test-model", budget)

	sr, err := c.RawModel().Stream(context.Background(), msgs("hi"))
	if err != nil {
		t.Fatalf("裸模型流式调用应成功: %v", err)
	}
	defer sr.Close()
	for {
		if _, err := sr.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("取帧应成功: %v", err)
		}
	}
	if got := budget.Used(); got != 16 {
		t.Fatalf("流式收尾应记真实 usage 16，实际 %d", got)
	}
}

func TestRawModelStreamFailureAccountsFailed(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Deltas: []string{"a", "b"}, ErrAfter: 1, Err: errors.New("stream broke")},
	}}
	budget := NewBudget(1000)
	c := NewClient(m, "test-model", budget)

	in := msgs("hi")
	sr, err := c.RawModel().Stream(context.Background(), in)
	if err != nil {
		t.Fatalf("建流应成功: %v", err)
	}
	defer sr.Close()
	var gotErr error
	for {
		_, rerr := sr.Recv()
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				gotErr = rerr
			}
			break
		}
	}
	if gotErr == nil {
		t.Fatal("流中途错误应交出")
	}
	// 失败面：prompt 侧估算、completion 记 0（拿不到 usage）。
	if got := budget.Used(); got != estimateMsgTokens(in) {
		t.Fatalf("失败流应按失败面记 %d，实际 %d", estimateMsgTokens(in), got)
	}
}

func TestRawModelBudgetExhaustedBlocksStream(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 10, Completion: 5},
	}}
	budget := NewBudget(100)
	budget.Add(100)
	c := NewClient(m, "test-model", budget)

	if _, err := c.RawModel().Stream(context.Background(), msgs("hi")); err == nil {
		t.Fatal("预算耗尽应报错")
	}
	if m.Calls != 0 {
		t.Fatalf("预算耗尽时底层模型一次都不该被调用，实际调了 %d 次", m.Calls)
	}
}

// ---------- 补充：工具绑定（ADK 路径）与不双计 ----------

func TestRawModelWithToolsKeepsAccounting(t *testing.T) {
	tm := &llmtest.ToolModel{
		Model:   &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "tool-ok", Prompt: 3, Completion: 2}}},
		ToolTag: "!",
	}
	budget := NewBudget(1000)
	c := NewClient(tm, "tool-model", budget)

	tc, ok := c.RawModel().(model.ToolCallingChatModel)
	if !ok {
		t.Fatal("计量模型应可派生工具绑定（ADK 绑工具路径不能断）")
	}
	bound, err := tc.WithTools([]*schema.ToolInfo{{Name: "calc"}})
	if err != nil {
		t.Fatalf("绑定工具应成功: %v", err)
	}
	out, err := bound.Generate(context.Background(), msgs("hi"))
	if err != nil {
		t.Fatalf("绑定后的调用应成功: %v", err)
	}
	if !strings.Contains(out.Content, "tool-ok") {
		t.Fatalf("Content = %q", out.Content)
	}
	if got := budget.Used(); got != 5 {
		t.Fatalf("绑定后的调用同样应记账 5，实际 %d", got)
	}
}

func TestFailoverChainRawModelSupportsToolBinding(t *testing.T) {
	tool := &llmtest.ToolModel{
		Model:   &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "tool-ok", Prompt: 4, Completion: 1}}},
		ToolTag: "!",
	}
	chain := &FallbackChain{Providers: []Provider{
		&llmtest.Provider{Label: "p1", ModelValue: tool, CtxTokens: 128_000, MaxOut: 4096},
	}}
	r, err := NewResilient(chain, ResilientConfig{})
	if err != nil {
		t.Fatal(err)
	}
	budget := NewBudget(1000)
	r.Budget = budget

	tc, ok := r.RawModelWithFailover().(model.ToolCallingChatModel)
	if !ok {
		t.Fatal("降级链裸模型应可派生工具绑定")
	}
	bound, err := tc.WithTools([]*schema.ToolInfo{{Name: "calc"}})
	if err != nil {
		t.Fatalf("绑定工具应成功: %v", err)
	}
	if _, err := bound.Generate(context.Background(), msgs("hi")); err != nil {
		t.Fatalf("绑定后的调用应成功: %v", err)
	}
	if got := budget.Used(); got != 5 {
		t.Fatalf("降级链裸模型路径应记账 5，实际 %d", got)
	}
}

func TestRawModelDoesNotDoubleCountNestedMetering(t *testing.T) {
	inner := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 10, Completion: 5},
	}}
	budget := NewBudget(1000)
	c1 := NewClient(inner, "m1", budget)
	// 把已计量的模型再塞进另一个 Client——同一笔物理调用只应记一次。
	c2 := NewClient(c1.RawModel(), "m2", budget)
	if _, err := c2.RawModel().Generate(context.Background(), msgs("hi")); err != nil {
		t.Fatalf("调用应成功: %v", err)
	}
	if got := budget.Used(); got != 15 {
		t.Fatalf("同一笔物理调用只应记一次（15），实际 %d", got)
	}
}

// ---------- 补充：与 callbacks 侧用量采集不双计（ctx 标记纪律） ----------

// ctxCapturingModel 捕获调用 ctx 的桩（断言「已记账」标记确实传到底层模型）。
type ctxCapturingModel struct {
	*llmtest.Model
	seen context.Context
}

func (m *ctxCapturingModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	m.seen = ctx
	return m.Model.Generate(ctx, in, opts...)
}

// 计量层记了账 → callbacks 侧的 NewUsageHandler 必须跳过同一笔（llm#132/llm#266）。
// 只配 Budget（无遥测出口）时**不得**打标——否则 callbacks 侧的用量遥测会被
// 预算静默吞掉（与 Client.generateRetry 同口径）。
func TestRawModelUsageAccountedMarkerDiscipline(t *testing.T) {
	// 配了遥测出口：应打标。
	stub := &ctxCapturingModel{Model: &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 10, Completion: 5},
	}}}
	c := NewClient(stub, "test-model", NewBudget(1000))
	c.OnUsage = func(stage string, prompt, completion int) {}
	if _, err := c.RawModel().Generate(context.Background(), msgs("hi")); err != nil {
		t.Fatal(err)
	}
	if stub.seen == nil {
		t.Fatal("底层模型应收到 ctx")
	}
	if !usageAccounted(stub.seen) {
		t.Fatal("计量层记账后应打「已记账」标记（callbacks 侧据此跳过发射，不双计）")
	}

	// 只配 Budget：不得打标（callbacks 侧的用量遥测不能被预算吞掉）。
	stub2 := &ctxCapturingModel{Model: &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 10, Completion: 5},
	}}}
	c2 := NewClient(stub2, "test-model", NewBudget(1000))
	if _, err := c2.RawModel().Generate(context.Background(), msgs("hi")); err != nil {
		t.Fatal(err)
	}
	if stub2.seen == nil {
		t.Fatal("底层模型应收到 ctx")
	}
	if usageAccounted(stub2.seen) {
		t.Fatal("只配 Budget 时不得打「已记账」标记（否则 callbacks 侧遥测被吞）")
	}
}

// ---------- 遥测出口归属：预算与遥测分开（预算不归防重面） ----------

// 入参 ctx 已被标记「已由别处记账」⇒ 本层不发 Client 侧遥测（否则同一笔被
// 记两次：外部出口一笔 + 本层一笔），但预算扣减照常（预算是预算扣减，不是
// 遥测出口——与 usage.go「Budget 不在防重面」同口径）。
func TestRawModelTelemetrySuppressedWhenCtxMarked(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 100, Completion: 50},
	}}
	budget := NewBudget(1000)
	var calls int
	c := NewClient(m, "test-model", budget)
	c.OnUsage = func(stage string, prompt, completion int) { calls++ }

	ctx := SkipCallbacksUsage(context.Background())
	if _, err := c.RawModel().Generate(ctx, msgs("hi")); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("入参 ctx 已标记「已由别处记账」时不应发 Client 侧遥测，实际发了 %d 次", calls)
	}
	if got := budget.Used(); got != 150 {
		t.Fatalf("预算扣减不受防重面影响，应记 150，实际 %d", got)
	}
}

// 入参 ctx 未标记 ⇒ 本层是记账方：Client 侧遥测发一次，预算照常扣。
func TestRawModelTelemetryEmittedWhenCtxUnmarked(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 100, Completion: 50},
	}}
	budget := NewBudget(1000)
	var calls int
	c := NewClient(m, "test-model", budget)
	c.OnUsage = func(stage string, prompt, completion int) { calls++ }

	if _, err := c.RawModel().Generate(context.Background(), msgs("hi")); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("未标记时应发 Client 侧遥测 1 次，实际 %d 次", calls)
	}
	if got := budget.Used(); got != 150 {
		t.Fatalf("预算应记 150，实际 %d", got)
	}
}

// ---------- Client 侧 UsageRecord 与 callbacks 侧同口径（Total/FinishReason） ----------

func TestRawModelUsageRecordCarriesTotalAndFinish(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Content: "ok", Prompt: 100, Completion: 50, FinishReason: "stop"},
	}}
	var recs []UsageRecord
	c := NewClient(m, "test-model", NewBudget(1000))
	c.OnUsageDetailed = func(stage string, rec UsageRecord) { recs = append(recs, rec) }

	if _, err := c.RawModel().Generate(context.Background(), msgs("hi")); err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 {
		t.Fatalf("应记 1 条，实际 %d 条", len(recs))
	}
	if recs[0].TotalTokens != 150 {
		t.Fatalf("TotalTokens 应为 prompt+completion=150，实际 %d", recs[0].TotalTokens)
	}
	if recs[0].FinishReason != "stop" {
		t.Fatalf("FinishReason = %q", recs[0].FinishReason)
	}
}

// ---------- 流式：消费方既不读也不 Close 时不得留存转发协程 ----------

func TestRawModelStreamAbandonedAccountsOnCtxCancel(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Deltas: []string{"a", "b"}, Prompt: 10, Completion: 2},
	}}
	budget := NewBudget(1000)
	c := NewClient(m, "test-model", budget)

	ctx, cancel := context.WithCancel(context.Background())
	sr, err := c.RawModel().Stream(ctx, msgs("hi"))
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close()
	// 消费方既不读也不 Close（流悬着）。
	before := runtime.NumGoroutine()
	cancel()

	// ctx 取消后按失败面记账（不许静默不记）：prompt 侧估算、completion 记 0。
	want := estimateMsgTokens(msgs("hi"))
	deadline := time.Now().Add(2 * time.Second)
	for budget.Used() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := budget.Used(); got != want {
		t.Fatalf("ctx 取消后应按失败面记 %d，实际 %d", want, got)
	}
	// 不得留下转发协程（拉取式：全程无常驻协程；AfterFunc 在 ctx 结束后即退出）。
	deadline = time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before+1 {
		t.Fatalf("流被放弃后不得留存转发协程：before=%d after=%d", before, got)
	}
}
