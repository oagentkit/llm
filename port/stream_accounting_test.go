package port

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oekit/concurrency/breaker"
)

// CompleteStream 非流式回落分支的熔断记账回归（此前 Failure/Abandon 双缺：
// 真实失败永不计入连败统计——该路径熔断永远跳不开；ctx 取消时半开探测占位
// 不释放，熔断停在半开直到探测超时才自愈）。

// fallbackChain 组一条只含非 StreamCompleter 环节的链（回落形态）。
func fallbackChain(b *Breakers, err error) (*Chain, *fakeCompleter) {
	f := &fakeCompleter{name: "only", err: err}
	chain := NewChain(
		WithCompleter("only", f),
		WithBreaker(b),
		WithRetries(0),
	)
	return chain, f
}

// TestCompleteStreamFallbackFailureTripsBreaker 真实失败计入连败统计：
// trip=1 时一次失败后熔断必须开闸（旧实现 Failure 缺失，熔断永不跳开）。
func TestCompleteStreamFallbackFailureTripsBreaker(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	b := NewBreakers(
		breaker.WithBreakerClock(clock),
		breaker.WithConsecutiveFailures(1),
		breaker.WithForcePass(24*time.Hour), // 关掉 1s 强制探活哨，不干扰状态断言
	)
	chain, f := fallbackChain(b, errors.New("上游 500"))

	ctx := context.Background()
	_, err := chain.CompleteStream(ctx, Request{Prompt: "hi", Stage: "R1"})
	if err == nil {
		t.Fatal("回落环节失败应上抛错误")
	}
	if f.calls != 1 {
		t.Fatalf("物理调用应恰好一次：calls = %d", f.calls)
	}
	if st := b.Get("only").State(); st != breaker.StateOpen {
		t.Fatalf("失败应计入连败并开闸（trip=1），state = %v", st)
	}
}

// cancelMidCallCompleter 模拟「调用在途时用户取消」：Complete 执行中取消 ctx
// 再返回错误（预取消的 ctx 会在 Allow 处就被拒，到不了 Complete）。
type cancelMidCallCompleter struct {
	cancel context.CancelFunc
	calls  int
}

func (c *cancelMidCallCompleter) Complete(ctx context.Context, req Request) (string, error) {
	c.calls++
	if c.cancel != nil {
		c.cancel()
	}
	return "", errors.New("上游 500")
}

// TestCompleteStreamFallbackCancelAbandonsProbe ctx 取消走 Abandon：半开探测
// 占位立即释放（紧接着的 Allow 可再次放行探测），不把熔断重新按失败处理。
func TestCompleteStreamFallbackCancelAbandonsProbe(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	b := NewBreakers(
		breaker.WithBreakerClock(clock),
		breaker.WithConsecutiveFailures(1),
		breaker.WithCooldown(time.Minute),
		breaker.WithForcePass(24*time.Hour),
	)
	mc := &cancelMidCallCompleter{}
	chain := NewChain(
		WithCompleter("only", mc),
		WithBreaker(b),
		WithRetries(0),
	)

	ctx := context.Background()
	_, _ = chain.CompleteStream(ctx, Request{Prompt: "hi", Stage: "R1"})
	if st := b.Get("only").State(); st != breaker.StateOpen {
		t.Fatalf("前置：首轮失败应开闸，state = %v", st)
	}
	if mc.calls != 1 {
		t.Fatalf("前置：首轮应真实调用一次，calls = %d", mc.calls)
	}
	// 冷却期满：这次 CompleteStream 的内部 Allow 即半开探测放行；探测调用在途
	// 时用户取消（Complete 执行中 cancel）→ ctx.Err() != nil → Abandon。
	now = now.Add(time.Minute + time.Second)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mc.cancel = cancel
	_, _ = chain.CompleteStream(cctx, Request{Prompt: "hi", Stage: "R1"})
	if mc.calls != 2 {
		t.Fatalf("探测应真实发起一次调用：calls = %d", mc.calls)
	}
	// 探测占位应已释放：再次 Allow 立即放行（新探测），而不是滞留半开到超时。
	if _, ok := b.Allow(ctx, "only"); !ok {
		t.Fatal("取消应 Abandon 释放半开探测占位，而不是滞留到探测超时")
	}
	if st := b.Get("only").State(); st == breaker.StateOpen {
		t.Fatal("Abandon 不是失败，不得把熔断推回 open")
	}
}
