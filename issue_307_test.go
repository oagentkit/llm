package llm

// llm#307 回归：本地/门禁类失败（fitInput 超窗、环内预算耗尽）被 tryProvider
// 记成模型的熔断 Failure——健康模型（零调用零失败）被这类失败熔断 5 分钟。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm/llmtest"
	"github.com/oagentkit/llm/port"
)

func TestFitInputFailureDoesNotTripBreaker_Issue307(t *testing.T) {
	stub := &llmtest.Model{Script: []llmtest.Resp{{Content: "ok"}}, RepeatLast: true}
	p := &llmtest.Provider{
		Label:      "main",
		ModelValue: stub,
		CtxTokens:  1000, // limit = 675 rune
		MaxOut:     500,
	}
	r, err := NewResilient(NewFallbackChain(p), ResilientConfig{
		BaseDelay: 1 * time.Millisecond,
		MaxDelay:  2 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewResilient: %v", err)
	}
	fallbacks := 0
	r.OnFallback = func(from, to, stage, reason string) { fallbacks++ }

	oversized := []*schema.Message{
		schema.UserMessage(strings.Repeat("u", 20)),
		{Role: schema.Assistant, Content: "", ToolCalls: llmtest.ToolCall("t", strings.Repeat("x", 5000))},
		{Role: schema.Tool, Content: strings.Repeat("r", 30)},
	}
	for i := 1; i <= 3; i++ {
		if _, err := r.Generate(context.Background(), "R1", oversized); err == nil {
			t.Fatalf("第 %d 次超窗调用应失败（context too long）", i)
		}
	}
	if stub.Calls != 0 {
		t.Fatalf("超窗输入应在本地被 fitInput 拦下，模型不该被调用：Calls=%d", stub.Calls)
	}
	if fallbacks != 0 {
		t.Fatalf("本地 fitInput 失败不应触发 OnFallback 降级事件，触发 %d 次", fallbacks)
	}

	// 第 4 次：正常小输入。健康模型（从未被调用、从未失败）→ 必须成功。
	out, err := r.Generate(context.Background(), "R1", []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("健康模型（0 次调用 0 次真实失败）在第 4 次正常调用被拒：%v", err)
	}
	if out.Content != "ok" || stub.Calls != 1 {
		t.Fatalf("第 4 次正常调用应成功调用模型一次：content=%q Calls=%d", out.Content, stub.Calls)
	}
}

func TestInLoopBudgetExhaustedNotBreakerFailure_Issue307(t *testing.T) {
	stub := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{
		{Err: errors.New("boom"), Prompt: 0, Completion: 0},
		{Content: "ok", Prompt: 1, Completion: 1},
	}}
	p := &llmtest.Provider{Label: "main", ModelValue: stub, CtxTokens: 128_000, MaxOut: 4096}
	r, err := NewResilient(NewFallbackChain(p), ResilientConfig{
		RetriesPerModel: 1,
		BaseDelay:       1 * time.Millisecond,
		MaxDelay:        2 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewResilient: %v", err)
	}
	fallbacks := 0
	r.OnFallback = func(from, to, stage, reason string) { fallbacks++ }

	// 预算恰好容一次失败面估算：第一拍失败记账后见底，环内复查返回预算耗尽。
	small := []*schema.Message{schema.UserMessage("hi")}
	r.Budget = NewBudget(estimateMsgTokens(small))
	_, err = r.Generate(context.Background(), "R1", small)
	if !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("环内预算耗尽应按 fatal 上抛预算哨兵，实际：%v", err)
	}
	if fallbacks != 0 {
		t.Fatalf("预算耗尽不是降级切换，不应触发 OnFallback，触发 %d 次", fallbacks)
	}

	// 预算耗尽不得污染模型健康统计：给足预算后正常调用必须成功。
	r.Budget = NewBudget(100_000)
	out, err := r.Generate(context.Background(), "R1", small)
	if err != nil {
		t.Fatalf("预算耗尽被误记为熔断失败，健康模型被拒：%v", err)
	}
	if out.Content != "ok" {
		t.Fatalf("期望 ok，实际 %q", out.Content)
	}
}
