package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oagentkit/llm/port"

	"github.com/oagentkit/llm/llmtest"
)

// Client 路径的调用前预算闸（补齐此前 Generate/GenerateJSON 全路径无闸的
// 遗留缺口——预算耗尽仍发起 provider 调用、事后扣减等于没有预算）。

// TestClientGenerateBudgetGateBlocksBeforeCall 入口闸：预算已耗尽时 Generate
// 不发起任何物理调用，直接报 port.ErrBudgetExhausted 哨兵。
func TestClientGenerateBudgetGateBlocksBeforeCall(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "ok"}}}
	budget := NewBudget(100)
	budget.Add(100) // 耗尽
	c := NewClient(m, "test", budget)

	_, err := c.Generate(context.Background(), "R1", msgs("hi"))
	if !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("应报预算哨兵：err = %v", err)
	}
	if m.Calls != 0 {
		t.Fatalf("预算耗尽不得发起物理调用：Calls = %d", m.Calls)
	}
}

// TestClientGenerateBudgetGateInLoopRecheck 环内复查：首轮物理失败面按估算记账
// （llm#191）恰好烧穿预算后，第二次尝试在退避等待之前被闸下（llm#186 同纪律，
// 此前只有 Resilient/port.Chain 两条路径有环内复查）。
func TestClientGenerateBudgetGateInLoopRecheck(t *testing.T) {
	m := &llmtest.Model{RepeatLast: false, Script: []llmtest.Resp{
		{Err: errors.New("boom")},
		{Content: "不应到达"},
	}}
	est := estimateMsgTokens(msgs("hi"))
	if est <= 0 {
		t.Fatalf("测试前提：msgs(\"hi\") 的估算应非零，got %d", est)
	}
	budget := NewBudget(est) // 恰好容一次失败面估算
	c := NewClient(m, "test", budget)
	c.BaseDelay = time.Millisecond
	c.MaxDelay = 2 * time.Millisecond

	_, err := c.Generate(context.Background(), "R1", msgs("hi"))
	if !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("环内预算复查应拦下第二次尝试：err = %v", err)
	}
	if m.Calls != 1 {
		t.Fatalf("第一次失败后预算已耗尽，第二次尝试不得发起：Calls = %d", m.Calls)
	}
	if budget.Used() < est {
		t.Fatalf("失败面应已记账：used = %d", budget.Used())
	}
}

// TestClientGenerateJSONBudgetGate GenerateJSON 同闸：两轮回喂共用 generateRetry
// 的单点闸门，回喂轮之前预算耗尽同样拦下。
func TestClientGenerateJSONBudgetGate(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "ok"}}}
	budget := NewBudget(100)
	budget.Add(100)
	c := NewClient(m, "test", budget)

	var out struct {
		A string `json:"a"`
	}
	err := c.GenerateJSON(context.Background(), "R1", msgs("hi"), &out)
	if !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("GenerateJSON 应同闸：err = %v", err)
	}
	if m.Calls != 0 {
		t.Fatalf("预算耗尽不得发起物理调用：Calls = %d", m.Calls)
	}
}

// TestClientGenerateNoBudgetGateWithoutBudget 未绑预算时闸常开（零行为，存量
// 调用不受影响）。
func TestClientGenerateNoBudgetGateWithoutBudget(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "ok"}}}
	c := NewClient(m, "test", nil)
	if _, err := c.Generate(context.Background(), "R1", msgs("hi")); err != nil {
		t.Fatalf("无预算不应有闸：err = %v", err)
	}
	if m.Calls != 1 {
		t.Fatalf("Calls = %d", m.Calls)
	}
}
