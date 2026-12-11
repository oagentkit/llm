package port

// llm#263：退避曲线单源 + 窄接口链补抖动与 Retry-After 采信。
//
// 此前窄接口链（port.Chain）带着自己的一份确定性倍增退避：并行任务共享窄
// 接口链时，429 重试在确定性时点上整队同步重撞（根包 llm#189 论证过的失效
// 形态），服务端 Retry-After 在此路径完全不可见。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/oekit/pkg/httpjson"
	"github.com/oekit/pkg/mathx"
)

// TestBackoffCurveDelay_Issue263 退避曲线（单源）的逐拍口径。
//
// 判据是「信息」不是「排版」：逐拍断言精确时长（抖动关闭 ⇒ 确定性）。
func TestBackoffCurveDelay_Issue263(t *testing.T) {
	noJitter := mathx.NewUnstable(0)
	cases := []struct {
		name    string
		curve   BackoffCurve
		attempt int
		want    time.Duration
	}{
		{
			name:    "首拍=基准",
			curve:   BackoffCurve{Base: 2 * time.Second, Ceil: 32 * time.Second, Jitter: noJitter},
			attempt: 1,
			want:    2 * time.Second,
		},
		{
			name:    "指数倍增",
			curve:   BackoffCurve{Base: 2 * time.Second, Ceil: 32 * time.Second, Jitter: noJitter},
			attempt: 3,
			want:    8 * time.Second,
		},
		{
			name:    "封顶档软上限（抖动关时=封顶）",
			curve:   BackoffCurve{Base: 2 * time.Second, Ceil: 32 * time.Second, Jitter: noJitter},
			attempt: 6,
			want:    32 * time.Second,
		},
		{
			name: "限流档地板（缺省 5s）",
			curve: BackoffCurve{
				Base: 2 * time.Second, Ceil: 32 * time.Second,
				MinDelay: RateLimitFloor, IsRateLimit: true, Jitter: noJitter,
			},
			attempt: 1,
			want:    5 * time.Second,
		},
		{
			name: "限流档地板关闭=首拍即基准",
			curve: BackoffCurve{
				Base: 2 * time.Second, Ceil: 32 * time.Second,
				IsRateLimit: true, Jitter: noJitter,
			},
			attempt: 1,
			want:    2 * time.Second,
		},
		{
			name: "限流档地板被封顶收口",
			curve: BackoffCurve{
				Base: 2 * time.Second, Ceil: 3 * time.Second,
				MinDelay: RateLimitFloor, IsRateLimit: true, Jitter: noJitter,
			},
			attempt: 1,
			want:    3 * time.Second,
		},
		{
			name: "非限流档不吃地板",
			curve: BackoffCurve{
				Base: 2 * time.Second, Ceil: 32 * time.Second,
				MinDelay: RateLimitFloor, IsRateLimit: false, Jitter: noJitter,
			},
			attempt: 1,
			want:    2 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.curve.Delay(tc.attempt); got != tc.want {
				t.Fatalf("Delay(%d)=%v, 期望 %v", tc.attempt, got, tc.want)
			}
		})
	}
}

// TestBackoffCurveJitter_Issue263 抖动存在且单边向上：[d, d(1+r))。
//
// 「抖动存在」不能靠单次抽样证（可能恰好等于基准）——多拍采样后断言不全等。
func TestBackoffCurveJitter_Issue263(t *testing.T) {
	curve := BackoffCurve{Base: 2 * time.Second, Ceil: 32 * time.Second, Jitter: mathx.NewUnstable(0.5)}
	same := 0
	for range 20 {
		d := curve.Delay(1)
		if d < 2*time.Second || d >= 3*time.Second {
			t.Fatalf("抖动须单边向上 ∈ [2s,3s), got %v", d)
		}
		if d == 2*time.Second {
			same++
		}
	}
	if same == 20 {
		t.Fatal("抖动必须存在（20 拍全等 = 没有打散）")
	}
}

// TestBackoffCurveSoftCeil_Issue263 封顶档是软上限：∈ [ceil, ceil·(1+r))，
// 且不早于计算退避（并发调用在最长档仍保持打散，llm#189）。
func TestBackoffCurveSoftCeil_Issue263(t *testing.T) {
	curve := BackoffCurve{Base: 2 * time.Second, Ceil: 32 * time.Second, Jitter: mathx.NewUnstable(0.5)}
	for range 20 {
		d := curve.Delay(10) // 计算退避 2s·2^9 = 1024s ≥ ceil ⇒ 封顶档
		if d < 32*time.Second || d >= 48*time.Second {
			t.Fatalf("封顶档须 ∈ [32s,48s), got %v", d)
		}
	}
}

// TestChainBackoffRateLimitFloor_Issue263 窄接口链的退避吃限流档地板：
// 429 失败的首拍等待 ≥ 封顶（地板 min(5s, ceil) 被封顶收口），非 429 失败
// 走基准。抖动关闭 ⇒ 逐拍确定。
func TestChainBackoffRateLimitFloor_Issue263(t *testing.T) {
	// 429：地板 = min(5s, 60ms) = 60ms ⇒ 首拍等待 = 60ms
	chain429 := NewChain(
		WithCompleter("m", &failingCompleter{err: &StatusError{Status: 429}}),
		WithRetries(1),
		WithBackoff(5*time.Millisecond, 60*time.Millisecond),
		WithBackoffJitter(0),
	)
	start := time.Now()
	_, err := chain429.Complete(context.Background(), Request{Prompt: "hi"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("429 应失败返回")
	}
	if elapsed < 60*time.Millisecond {
		t.Fatalf("限流档首拍应吃地板（≥60ms）, elapsed=%v", elapsed)
	}

	// 非 429：首拍等待 = 基准 5ms
	chain500 := NewChain(
		WithCompleter("m", &failingCompleter{err: &StatusError{Status: 500}}),
		WithRetries(1),
		WithBackoff(5*time.Millisecond, 60*time.Millisecond),
		WithBackoffJitter(0),
	)
	start = time.Now()
	if _, err := chain500.Complete(context.Background(), Request{Prompt: "hi"}); err == nil {
		t.Fatal("500 应失败返回")
	}
	elapsed = time.Since(start)
	if elapsed >= 60*time.Millisecond {
		t.Fatalf("非限流档不应吃地板, elapsed=%v", elapsed)
	}
}

// TestChainBackoffRetryAfter_Issue263 窄接口链采信服务端 Retry-After 建议。
//
// 建议经传输层捕获写入 sink（httpjson.RetryAfterTransport）——链每轮物理调用
// 换新 sink（与根包 generateRetry 同纪律），失败后的等待读本轮 sink。
func TestChainBackoffRetryAfter_Issue263(t *testing.T) {
	// 带建议：等待应被服务端建议取代（1s ≫ 本地曲线 1ms）
	withHint := NewChain(
		WithCompleter("m", &retryAfterCompleter{err: &StatusError{Status: 429}, hint: "1"}),
		WithRetries(1),
		WithBackoff(time.Millisecond, 5*time.Millisecond),
		WithBackoffJitter(0),
	)
	start := time.Now()
	if _, err := withHint.Complete(context.Background(), Request{Prompt: "hi"}); err == nil {
		t.Fatal("429 应失败返回")
	}
	elapsed := time.Since(start)
	if elapsed < time.Second {
		t.Fatalf("服务端 Retry-After 建议应被采信（等 ≥1s）, elapsed=%v", elapsed)
	}

	// 无建议：回落本地曲线（1ms）
	noHint := NewChain(
		WithCompleter("m", &retryAfterCompleter{err: &StatusError{Status: 429}}),
		WithRetries(1),
		WithBackoff(time.Millisecond, 5*time.Millisecond),
		WithBackoffJitter(0),
	)
	start = time.Now()
	if _, err := noHint.Complete(context.Background(), Request{Prompt: "hi"}); err == nil {
		t.Fatal("429 应失败返回")
	}
	elapsed = time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("无建议时应走本地曲线, elapsed=%v", elapsed)
	}
}

// failingCompleter 恒定失败的 Completer（退避口径测试用）。
type failingCompleter struct {
	err error
}

func (c *failingCompleter) Complete(ctx context.Context, req Request) (string, error) {
	return "", c.err
}

// retryAfterCompleter 失败前经传输层捕获一次 429 的服务端建议
// （hint 非空 ⇒ 响应带 Retry-After 头）。
type retryAfterCompleter struct {
	err  error
	hint string
}

func (c *retryAfterCompleter) Complete(ctx context.Context, req Request) (string, error) {
	tr := httpjson.RetryAfterTransport{Base: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		if c.hint != "" {
			h.Set("Retry-After", c.hint)
		}
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader("{}")),
			Request:    r,
		}, nil
	})}
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://llm-port.invalid", nil)
	if err != nil {
		return "", err
	}
	resp, err := tr.RoundTrip(req2)
	if err == nil {
		_ = resp.Body.Close()
	}
	return "", c.err
}

// roundTripperFunc 把函数适配成 http.RoundTripper。
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestIsRateLimitError_Issue263 限流判定面（结构化通道）：*StatusError 与
// 鸭子接口 HTTPStatusCode() int 都认，别的错误不认。
func TestIsRateLimitError_Issue263(t *testing.T) {
	if !IsRateLimitError(&StatusError{Status: 429}) {
		t.Fatal("StatusError{429} 应判限流")
	}
	if IsRateLimitError(&StatusError{Status: 500}) {
		t.Fatal("StatusError{500} 不应判限流")
	}
	if IsRateLimitError(errors.New("boom")) {
		t.Fatal("无状态码的错误不应判限流")
	}
	if !IsRateLimitError(&statusCodeError{code: 429}) {
		t.Fatal("鸭子接口 HTTPStatusCode()=429 应判限流")
	}
	if IsRateLimitError(nil) {
		t.Fatal("nil 不应判限流")
	}
}

// statusCodeError 鸭子接口形态的 provider 错误（结构化状态码契约）。
type statusCodeError struct {
	code int
}

func (e *statusCodeError) Error() string       { return "provider error" }
func (e *statusCodeError) HTTPStatusCode() int { return e.code }
