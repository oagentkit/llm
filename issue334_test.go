package llm

// 回归（llm#334）：NewClient / Client.WithBudget / Resilient.WithBudget 只按接口 nil 判断
// ——typed-nil TokenAccountant 绕过未绑定预算口径，Used/Add/Remaining 在 nil
// 接收者上 panic（port.WithBudget 已按 llm#328 同判据拦截）。

import (
	"context"
	"errors"
	"testing"

	"github.com/oagentkit/llm/port"
)

type typedNilAccountant struct{ TokenAccountant }

func TestBudgetTypedNilTreatedAsUnbound(t *testing.T) {
	var nb *typedNilAccountant

	// NewClient 构造入口
	c := NewClient(nil, "m", nb)
	if got := c.UsedTokens(); got != 0 {
		t.Fatalf("NewClient typed-nil 预算 UsedTokens 应为 0，实得 %d", got)
	}
	if c.BoundBudget() != nil {
		t.Fatal("NewClient typed-nil 预算 BoundBudget 应归一为 nil")
	}
	if err := c.budgetGate("s"); err != nil {
		t.Fatalf("typed-nil 预算应与未绑定同口径（闸常开），实得 %v", err)
	}

	// Client.WithBudget 注入入口
	g := NewClient(nil, "m", NewBudget(100)).WithBudget(nb)
	if got := g.UsedTokens(); got != 0 {
		t.Fatalf("Client.WithBudget typed-nil UsedTokens 应为 0，实得 %d", got)
	}
	if bh, ok := g.(BudgetHolder); !ok || bh.BoundBudget() != nil {
		t.Fatal("Client.WithBudget typed-nil 应不绑定预算")
	}
	if err := g.(*Client).budgetGate("s"); err != nil {
		t.Fatalf("Client.WithBudget typed-nil 闸应常开，实得 %v", err)
	}

	// 导出字段直构路径
	c2 := &Client{Budget: nb}
	if c2.UsedTokens() != 0 {
		t.Fatal("直构 Client.Budget typed-nil UsedTokens 应为 0")
	}
	if err := (&meteredModel{client: &Client{Budget: nb}}).budgetGate(); err != nil {
		t.Fatalf("裸模型预算闸对 typed-nil 应常开，实得 %v", err)
	}

	// Resilient.WithBudget 注入入口
	rg := (&Resilient{}).WithBudget(nb)
	if got := rg.UsedTokens(); got != 0 {
		t.Fatalf("Resilient.WithBudget typed-nil UsedTokens 应为 0，实得 %d", got)
	}
	if bh, ok := rg.(BudgetHolder); !ok || bh.BoundBudget() != nil {
		t.Fatal("Resilient.WithBudget typed-nil 应不绑定预算")
	}

	// 导出字段直构路径（walkChain 预算闸）
	r2 := &Resilient{Budget: nb, chain: &FallbackChain{}}
	if r2.UsedTokens() != 0 {
		t.Fatal("直构 Resilient.Budget typed-nil UsedTokens 应为 0")
	}
	if _, err := r2.walkChain(context.Background(), "s", func(Provider) error { return nil }); err == nil {
		t.Fatal("空链应返回错误")
	}

	// 普通预算行为不变：NewBudget 仍生效
	real := NewClient(nil, "m", NewBudget(5))
	if err := real.budgetGate("s"); err != nil {
		t.Fatalf("未耗尽预算闸应放行，实得 %v", err)
	}
	real.Budget.Add(5)
	if err := real.budgetGate("s"); !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("耗尽预算应返回 ErrBudgetExhausted，实得 %v", err)
	}
}
