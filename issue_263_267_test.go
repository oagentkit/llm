package llm

// llm#263：退避曲线单源（根包与窄接口链共用一份）。
// llm#267：限流档最小等待地板可关 + Retry-After 错误侧回落（显式开关）。

import (
	"context"
	"testing"
	"time"

	"github.com/oagentkit/llm/llmtest"
	"github.com/oagentkit/llm/port"
	"github.com/oekit/pkg/mathx"
)

// TestRootAndPortBackoffSameCurve_Issue263 两条路径同一条曲线：
// 根包（eino 路径）与窄接口链（port 路径）的逐拍时长必须逐字一致
// （抖动关闭时逐拍确定 ⇒ 可直接比值）。
func TestRootAndPortBackoffSameCurve_Issue263(t *testing.T) {
	noJitter := mathx.NewUnstable(0)
	cases := []struct {
		name        string
		attempt     int
		base        time.Duration
		ceil        time.Duration
		isRateLimit bool
	}{
		{"首拍", 1, 2 * time.Second, 32 * time.Second, false},
		{"第三拍", 3, 2 * time.Second, 32 * time.Second, false},
		{"封顶档", 6, 2 * time.Second, 32 * time.Second, false},
		{"限流档首拍", 1, 2 * time.Second, 32 * time.Second, true},
		{"限流档第三拍", 3, 2 * time.Second, 32 * time.Second, true},
		{"小封顶", 4, time.Second, 3 * time.Second, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := backoffDelayJittered(tc.attempt, tc.base, tc.ceil, tc.isRateLimit, noJitter)
			portCurve := port.BackoffCurve{
				Base:        tc.base,
				Ceil:        tc.ceil,
				MinDelay:    port.RateLimitFloor,
				IsRateLimit: tc.isRateLimit,
				Jitter:      noJitter,
			}.Delay(tc.attempt)
			if root != portCurve {
				t.Fatalf("两条路径曲线分叉: 根包=%v 窄接口链=%v", root, portCurve)
			}
		})
	}
}

// TestRateLimitRetryMinDelay_Issue267 限流档最小等待地板的开关：
// 缺省=既有行为（min(5s, ceil)）；WithRetryMinDelay(d>0)=自定义；
// WithRetryMinDelay(d<=0)=关地板（首拍即基准）。
func TestRateLimitRetryMinDelay_Issue267(t *testing.T) {
	newModel := func(opts ...RateLimitRetryOption) *RateLimitRetryModel {
		base := []RateLimitRetryOption{
			WithRetryAttempts(6),
			WithRetryBaseDelay(2 * time.Second),
			WithRetryMaxDelay(32 * time.Second),
			WithRetryJitterRatio(0),
		}
		base = append(base, opts...)
		return WithRateLimitRetry(&llmtest.Model{}, base...).(*RateLimitRetryModel)
	}

	// 缺省：地板 = min(5s, ceil) ⇒ 首拍 5s（存量行为不变）
	def := newModel()
	if got := def.backoffCurve().Delay(1); got != 5*time.Second {
		t.Fatalf("缺省限流档地板应为 5s, got %v", got)
	}
	// 自定义地板
	custom := newModel(WithRetryMinDelay(3 * time.Second))
	if got := custom.backoffCurve().Delay(1); got != 3*time.Second {
		t.Fatalf("自定义地板应为 3s, got %v", got)
	}
	// 关地板
	off := newModel(WithRetryMinDelay(0))
	if got := off.backoffCurve().Delay(1); got != 2*time.Second {
		t.Fatalf("关地板后首拍应=基准 2s, got %v", got)
	}
	// 关地板的负值档同样=关
	neg := newModel(WithRetryMinDelay(-time.Second))
	if got := neg.backoffCurve().Delay(1); got != 2*time.Second {
		t.Fatalf("d<=0 应关地板, got %v", got)
	}
}

// TestRateLimitRetryMinDelaySequence_Issue267 收编判据（等待序列逐拍）：
//
//   - 缺省：5s/5s/8s/16s/32s（存量曲线，逐字节不变）；
//   - 关地板：2s/4s/8s/16s/32s —— 与 retry.Config{Delay:2s, Exponential,
//     MaxDelay:32s} 逐拍一致（自持退避口径可无损收编）。
func TestRateLimitRetryMinDelaySequence_Issue267(t *testing.T) {
	newModel := func(opts ...RateLimitRetryOption) *RateLimitRetryModel {
		base := []RateLimitRetryOption{
			WithRetryAttempts(6),
			WithRetryBaseDelay(2 * time.Second),
			WithRetryMaxDelay(32 * time.Second),
			WithRetryJitterRatio(0),
		}
		base = append(base, opts...)
		return WithRateLimitRetry(&llmtest.Model{}, base...).(*RateLimitRetryModel)
	}

	defWant := []time.Duration{5 * time.Second, 5 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second}
	def := newModel()
	for i, want := range defWant {
		if got := def.backoffCurve().Delay(i + 1); got != want {
			t.Fatalf("缺省第 %d 拍=%v, 期望 %v", i+1, got, want)
		}
	}

	offWant := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second}
	off := newModel(WithRetryMinDelay(0))
	for i, want := range offWant {
		if got := off.backoffCurve().Delay(i + 1); got != want {
			t.Fatalf("关地板第 %d 拍=%v, 期望 %v", i+1, got, want)
		}
	}
}

// TestRateLimitRetryAfterFallback_Issue267 Retry-After 的错误侧回落：
// sink 无值时从错误链取建议（裸模型消费方的建议来处）；缺省关闭 ⇒
// 存量等待序列逐字节不变。
func TestRateLimitRetryAfterFallback_Issue267(t *testing.T) {
	hintErr := &retryAfterHintError{hint: 30 * time.Millisecond}

	newModel := func(opts ...RateLimitRetryOption) *RateLimitRetryModel {
		base := []RateLimitRetryOption{
			WithRetryAttempts(2),
			WithRetryBaseDelay(time.Millisecond),
			WithRetryMaxDelay(time.Second),
			WithRetryJitterRatio(0),
			WithRetryMinDelay(0), // 地板关掉，让「本地曲线 vs 服务端建议」可比
		}
		base = append(base, opts...)
		return WithRateLimitRetry(&llmtest.Model{}, base...).(*RateLimitRetryModel)
	}

	// 开启回落：错误链的建议被采信（等 ≥ 建议时长）
	on := newModel(WithRetryAfterFallback(true))
	start := time.Now()
	if err := on.backoffCurve().Wait(context.Background(), 1, hintErr); err != nil {
		t.Fatalf("等待不应失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("错误侧 Retry-After 建议应被采信, elapsed=%v", elapsed)
	}

	// 缺省（未开启）：回落关闭 ⇒ 走本地曲线（基准 1ms）
	off := newModel()
	start = time.Now()
	if err := off.backoffCurve().Wait(context.Background(), 1, hintErr); err != nil {
		t.Fatalf("等待不应失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 30*time.Millisecond {
		t.Fatalf("缺省不得采信错误侧建议（存量序列不变）, elapsed=%v", elapsed)
	}
}

// TestRateLimitRetryAfterFallbackWired_Issue267 回落开关真的接进了重试环：
// 失败包的错误链带建议 ⇒ 退避按服务端建议等待（裸模型消费方形态）。
func TestRateLimitRetryAfterFallbackWired_Issue267(t *testing.T) {
	stub := &llmtest.Model{
		Script:     []llmtest.Resp{{Err: &retryAfterHintError{hint: 30 * time.Millisecond}}},
		RepeatLast: true,
	}
	m := WithRateLimitRetry(stub,
		WithRetryAttempts(2),
		WithRetryBaseDelay(time.Millisecond),
		WithRetryMaxDelay(time.Second),
		WithRetryJitterRatio(0),
		WithRetryMinDelay(0),
		WithRetryAfterFallback(true),
	)
	start := time.Now()
	_, err := m.Generate(context.Background(), rlMsgs())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("耗尽后应上抛错误")
	}
	if elapsed < 30*time.Millisecond {
		t.Fatalf("重试环的退避应按错误侧建议等待, elapsed=%v", elapsed)
	}
}

// retryAfterHintError 错误链上带 Retry-After 建议的错误（裸模型消费方形态：
// 建议不在 ctx sink 里，在失败包本身）。
type retryAfterHintError struct {
	hint time.Duration
}

func (e *retryAfterHintError) Error() string { return "provider 429" }

// RetryAfter 实现 duck 契约（与 oekit/concurrency/retry/httpx 的错误侧
// 提取单源同口径：RetryAfter() (time.Duration, bool)）。
func (e *retryAfterHintError) RetryAfter() (time.Duration, bool) {
	if e.hint <= 0 {
		return 0, false
	}
	return e.hint, true
}
