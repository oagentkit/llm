package port

// llm#304：BackoffCurve.Delay 高 attempt 位移/乘法溢出——旧实现
// base*time.Duration(1<<uint(attempt-1)) 在 attempt ≥ 6x 时溢出，封顶档
// 跌回 Base（长重试序列变成密集重试）。修复：有界翻倍到 ceil 即停。

import (
	"testing"
	"time"

	"github.com/oekit/pkg/mathx"
)

func TestBackoffCurveDelayNoOverflowAtHighAttempts_Issue304(t *testing.T) {
	noJitter := mathx.NewUnstable(0)
	c := BackoffCurve{Base: time.Second, Ceil: 30 * time.Second, Jitter: noJitter}
	for _, attempt := range []int{6, 7, 63, 64, 100, 1000, 1 << 62} {
		if got := c.Delay(attempt); got != 30*time.Second {
			t.Fatalf("Delay(%d)=%v，期望封顶 30s（高 attempt 不得溢出跌回 Base）", attempt, got)
		}
	}

	// 抖动启用时封顶档仍为 [Ceil, Ceil*(1+ratio))，不得回落到 Base。
	jc := BackoffCurve{Base: time.Second, Ceil: 30 * time.Second, Jitter: mathx.NewUnstable(0.5)}
	for _, attempt := range []int{63, 64, 100, 1 << 62} {
		d := jc.Delay(attempt)
		if d < 30*time.Second || d >= 45*time.Second {
			t.Fatalf("抖动封顶档 Delay(%d)=%v，期望 ∈ [30s,45s)", attempt, d)
		}
	}

	// 软封顶前一拍必须仍按指数增长，不能提前拉满（保既有曲线口径）。
	c2 := BackoffCurve{Base: 2 * time.Second, Ceil: 32 * time.Second, Jitter: noJitter}
	if got := c2.Delay(4); got != 16*time.Second {
		t.Fatalf("Delay(4)=%v，期望 16s", got)
	}
	if got := c2.Delay(5); got != 32*time.Second {
		t.Fatalf("Delay(5)=%v，期望 32s", got)
	}
}
