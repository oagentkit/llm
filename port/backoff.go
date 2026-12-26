package port

// 退避曲线单源（llm#263）——本文件是**曲线与取舍**的唯一实现。
//
// 此前只有根包那条路径（client.go 的 waitBackoffGap / backoffDelayJittered、
// ratelimit_retry.go 的模型级限流退避装饰器）有抖动与 Retry-After 采信，
// 窄接口链（Chain）带着自己的一份确定性倍增：并行任务共享窄接口链时，
// 429 重试在确定性时点上整队同步重撞（根包 llm#189 论证过的失效形态），
// 服务端 Retry-After 在窄接口路径完全不可见。
//
// 「两条路径共用同一份实现」的承诺此前只覆盖预算与成本（llm.CostTracker ==
// port.CostTracker），退避不在其中——本文件把它补齐：根包两条路径改调这里，
// 窄接口链也用这里，曲线只有一份。
//
// 依赖纪律：本包**不引 eino**——抖动器取自 oekit/pkg/mathx，Retry-After 的
// 捕获/解析/取舍取自 oekit/pkg/httpjson。

import (
	"context"
	"errors"
	"time"

	"github.com/oekit/pkg/httpjson"
	"github.com/oekit/pkg/mathx"
)

// RateLimitFloor 限流档最小等待地板的缺省值：429 初撞不该 2s 就重撞
// （限流窗口通常比本地曲线长）。
//
// 地板是**合理缺省但必须有开关**（llm#267）：只借判定面、曲线完全跟根包的
// 消费形态需要把它关掉（此时首拍即 Base）。
const RateLimitFloor = 5 * time.Second

// DefaultChainJitterRatio 窄接口链退避的抖动比例（单边向上），与根包
// retryJitter 同比例——两条路径的退避行为须一致（llm#263 验收判据）。
const DefaultChainJitterRatio = 0.5

// BackoffCurve 退避曲线参数（曲线单源的口径入参）。
//
// 零值不可直接当「缺省」用：Base/Ceil 必须由调用方显式给出（根包给
// retryPolicy 的 base/ceil，窄接口链给 WithBackoff 的 base/max）。
type BackoffCurve struct {
	// Base 退避基准（首拍等待）。
	Base time.Duration
	// Ceil 退避封顶（**软上限**——见 Delay 的封顶档说明）。
	Ceil time.Duration
	// MinDelay 限流档最小等待地板：限流失败时首两拍不得早于该值。
	//
	//	>0  自定义地板（地板本身仍以 Ceil 封顶——地板不得高于封顶）；
	//	<=0 无地板（首拍即 Base）。
	//
	// 缺省地板由调用方显式给（min(RateLimitFloor, Ceil)），这样「关地板」
	// 与「用缺省地板」在本结构里不靠哨兵值区分（llm#267 的开关语义）。
	MinDelay time.Duration
	// IsRateLimit 是否限流档：限流档启用最小等待地板并采信服务端
	// Retry-After 建议；非限流档只用本地曲线。
	IsRateLimit bool
	// Jitter 抖动器（单边向上：[d, d(1+ratio))；零值 = 关抖动，曲线退化为
	// 确定性倍增）。
	Jitter mathx.Unstable
	// RetryAfterFromError 是否在 ctx sink 无建议时回落到**错误链**上的建议。
	//
	// 缺省 false：存量等待序列逐字节不变（开/关是显式选择，不是行为漂移）。
	// 裸模型消费方不经传输层包装 ⇒ sink 里没有建议，错误链里才有——此时
	// 需要显式开启才采信（llm#267）。
	RetryAfterFromError bool
}

// Delay 第 attempt 拍（**1 基**）的退避时长：本地指数曲线 + 单边向上抖动。
//
// 曲线口径（与根包既有实现逐字等价，llm#263 搬家不改语义）：
//
//   - 限流档的最小等待地板：min(MinDelay, Ceil)（MinDelay<=0 时无地板，
//     首拍即 Base）；
//   - 计算退避 = max(Base·2^(attempt-1), 地板)；
//   - 封顶档是**软上限**：计算退避 >= Ceil 时不再硬钳到 Ceil，而在
//     [Ceil, Ceil·(1+ratio)) 内抖动——「先抖动后钳制」会把封顶档所有并发
//     调用的等待削成同一毫秒，429 群撞恰在退避最长、最该打散的档位复活
//     （根包 llm#189）；
//   - 未到封顶的档位仍硬钳 Ceil（低档位抖动越过 Ceil 的部分不放大上限）。
func (c BackoffCurve) Delay(attempt int) time.Duration {
	base, ceil := c.Base, c.Ceil
	if base <= 0 {
		base = time.Nanosecond
	}
	if ceil <= 0 {
		ceil = base
	}
	if attempt < 1 {
		attempt = 1
	}
	minDelay := base
	if c.IsRateLimit && c.MinDelay > 0 {
		minDelay = min(c.MinDelay, ceil)
	}
	// 有界倍增（llm#304）：逐拍翻倍到 ceil 即停——旧写法 base*2^(attempt-1)
	// 在高 attempt 下左移/乘法溢出，本已封顶的退避会跌回 Base。翻倍前先看
	// 是否越过 ceil/2，避免 base·2 自身溢出。
	delay := base
	for i := 1; i < attempt && delay < ceil; i++ {
		if delay > ceil/2 {
			delay = ceil
			break
		}
		delay *= 2
	}
	if minDelay > delay {
		delay = minDelay
	}
	if delay >= ceil {
		return c.Jitter.UpwardDuration(ceil)
	}
	return min(c.Jitter.UpwardDuration(delay), ceil)
}

// Wait 退避等待：曲线取 Delay，按取舍规则采信服务端建议（Retry-After），
// 然后等 ctx 取消或等待结束。ctx 取消原样上抛（ctx.Err()）。
//
// Retry-After 取值链（两级，单源取舍）：
//
//  1. ctx sink——传输层（httpjson.RetryAfterTransport）捕获的建议；
//  2. 错误链——RetryAfterFromError 为真且 sink 无值时的回落（同一失败包里
//     带出的建议，语义同源）。
//
// 采信与否仍由 SelectRetryDelay 的钳制规则决定（≤5min 或短于本地曲线才
// 采信）；长限流交降级链处置，不原地等。
func (c BackoffCurve) Wait(ctx context.Context, attempt int, err error) error {
	delay := c.Delay(attempt)
	if c.IsRateLimit {
		hint := httpjson.RetryAfterFrom(ctx)
		if hint <= 0 && c.RetryAfterFromError {
			hint = retryAfterHintFromError(err)
		}
		if hint > 0 {
			delay = httpjson.SelectRetryDelay(delay, hint)
		}
	}
	// 计时器显式释放：time.After 的计时器在 ctx 先取消时仍 armed 到自然
	// 触发——取消路径上白挂一个最长 5 分钟的 timer（Retry-After 采信上限）。
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryAfterHintFromError 从错误链提取服务端退避建议（错误侧回落）。
//
// 契约与 oekit/concurrency/retry/httpx.RetryAfterHint 一致：鸭子接口
// RetryAfter() (time.Duration, bool) + errors.As 穿透错误链。httpx 侧是
// eino 路径的判定面（根包用），窄接口层不引它，按同一契约自取——语义逐字
// 相同（同方法名 + errors.As），不是第二套提取规则。
func retryAfterHintFromError(err error) time.Duration {
	if err == nil {
		return 0
	}
	var carrier interface {
		RetryAfter() (time.Duration, bool)
	}
	if errors.As(err, &carrier) {
		if d, ok := carrier.RetryAfter(); ok {
			return d
		}
	}
	return 0
}

// statusCoder 结构化 HTTP 状态码契约（鸭子类型）：宿主/provider 的错误
// 实现该接口即进入结构化判定，与具体 SDK 类型解耦（与根包 llm#210 的
// 契约同名同义）。
type statusCoder interface {
	HTTPStatusCode() int
}

// IsRateLimitError 判定错误是否限流类（HTTP 429）。
//
// 窄接口层的限流判定面（根包的同名判定面走文本 marker + SDK 特例，依赖
// eino 路径的错误形态，不适用于本包）：本包只认两条结构化通道——
//
//  1. *StatusError（宿主 transport 的错误形态，本包的原生载体）；
//  2. 鸭子接口 HTTPStatusCode() int（provider 层可扩展契约）。
//
// 退避曲线的限流档（最小等待地板 + Retry-After 采信）按此判定。
func IsRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	if se, ok := errors.AsType[*StatusError](err); ok {
		return se.Status == 429
	}
	var sc statusCoder
	if errors.As(err, &sc) {
		return sc.HTTPStatusCode() == 429
	}
	return false
}
