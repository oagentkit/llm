package port

// 流式窄接口（llm#258）——降级链的**流式形态**。
//
// 此前本包只有 Complete(ctx, req) (string, error) 一条非流式窄接口：宿主想
// 接流式模型，只能自己另起一条链，降级/预算/熔断三样治理在流式路径上全部
// 落空——「两条路径共用同一份实现」的承诺此前只覆盖预算与成本。
//
// 本文件把流式纳入同一条链：StreamCompleter 是**可选扩展**（既有 Completer
// 实现零改动），Chain.CompleteStream 走与 Complete 同一套降级/预算/熔断治理。
//
// # 流式与降级的关系（钉死的语义，不留隐式空间）
//
//  1. **降级只发生在建流前**：流一旦建立并吐过增量，失败不再切下一环——
//     消费方已经看到半截输出，静默换一环会把两段内容拼在一起（要么重复、
//     要么错序）。建流前失败（含宿主返回错误）照常切下一环。
//  2. **预算判定仍在调用前**：与 Complete 同口径（事后扣减等于没有预算）。
//  3. **熔断记账在流收尾时发生**：建流成功不等于调用成功——成功/失败由流
//     的收尾决定（终态错误 = 失败，源通道关闭 = 成功）。
//  4. **环内重试只覆盖建流前失败**：已建流的失败不得重放（同 1）。
//
// # 消费方纪律
//
// 返回的通道由链关闭；消费方必须**排空通道**或**取消 ctx**——链的转发协程
// 会一直读到源通道关闭为止，不排空即悬挂（与 http.Response.Body 必须关闭
// 同一纪律）。

import (
	"context"
	"fmt"
	"strings"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/pkg/httpjson"
)

// Delta 流式增量的一段。
//
// Text 是增量文本（宿主自己决定如何切段）；Err 非 nil 时表示**流在此终止**
// ——该段之后不再有增量，Err 即终态错误（消费方据此判定整次调用失败）。
type Delta struct {
	// Text 增量文本。
	Text string
	// Err 终态错误（非 nil 时该段之后流终止）。
	Err error
}

// StreamCompleter 可选的流式扩展接口：能以流式形态完成一次调用。
//
// 实现它即可接进 Chain.CompleteStream；未实现时链回落到非流式 Complete
// （整段输出作为单条增量交出）——既有宿主零改动。
type StreamCompleter interface {
	Completer
	// CompleteStream 建立流并返回增量通道。
	//
	// 契约：
	//   - 建流失败（错误）⇒ 返回错误，链据此切下一环；
	//   - 建流成功 ⇒ 返回增量通道，通道**必须由实现方关闭**（关闭 = 正常
	//     收尾）；中途失败以 Delta{Err: ...} 交出（已吐出的增量对消费方可见）。
	CompleteStream(ctx context.Context, req Request) (<-chan Delta, error)
}

// CompleteStream 走降级链完成一次**流式**调用。
//
// 与 Complete 的差异是流式特有的三条（语义见本文件头）：降级只发生在建流前、
// 熔断记账在流收尾时发生、环内重试只覆盖建流前失败。预算前置判定与判定结论
// 外泄（RetryVerdictError）与 Complete 同口径。
//
// 返回的通道由链关闭；消费方必须排空通道或取消 ctx。
func (c *Chain) CompleteStream(ctx context.Context, req Request) (<-chan Delta, error) {
	if len(c.entries) == 0 {
		return nil, ErrEmptyChain
	}
	if err := c.budgetGate(); err != nil {
		return nil, err
	}

	var lastErr error
	for _, e := range c.entries {
		// ctx 已取消/超时 → 不再发起调用（拿一个死 context 去请求模型没有意义）。
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 预算逐环节复查（与 Complete 同口径）：越早短路越省钱。
		if err := c.budgetGate(); err != nil {
			return nil, err
		}
		gen, allowed := c.breakers.Allow(ctx, e.name)
		if !allowed {
			// 熔断拒绝放行 → 切下一环。
			lastErr = fmt.Errorf("%w: %s", ErrCircuitOpen, e.name)
			continue
		}
		out, err := c.attemptStream(ctx, e, req, gen)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			// 用户主动中止：原样上抛，不当作模型故障。
			return nil, err
		}
	}
	if lastErr == nil {
		lastErr = ErrEmptyChain
	}
	return nil, lastErr
}

// attemptStream 在一个环节内完成一次流式调用（环内重试只覆盖建流前失败）。
//
// 熔断记账口径与 attempt 对齐：一次 Allow 放行（含内部 N 次建流前重试）只
// 在收口处报一次 Failure/Success/Abandon——但流式路径的「收口」在流结束时
// （见 forwardStream）：建流前失败在此报，已建流的成败由转发协程报。
func (c *Chain) attemptStream(ctx context.Context, e chainEntry, req Request, gen uint64) (<-chan Delta, error) {
	sc, ok := e.c.(StreamCompleter)
	if !ok {
		// 非流式环节：整段输出作为单条增量交出（既有宿主零改动的回落）。
		// 熔断记账口径与 attempt 对齐（本分支无环内重试，Complete 失败即该
		// 环节的最终结局）：此前只报 accountFailed，Failure/Abandon 双缺——
		// 真实失败永不计入连败统计，该路径的熔断永远跳不开（成功却记
		// Success，记账不对称）；ctx 取消时半开探测占位不释放，熔断停在
		// 半开直到探测超时才自愈。
		out, err := e.c.Complete(ctx, req)
		if err != nil {
			c.accountFailed(e.name, req)
			if ctx.Err() != nil {
				// 用户主动中止：放弃这次放行，不计失败统计（连续取消会误熔断，
				// 与 attempt 同口径）。
				c.breakers.Abandon(e.name, gen)
				return nil, err
			}
			c.breakers.Failure(ctx, e.name, gen)
			return nil, withVerdict(err, verdictOf(c.classify, err))
		}
		c.breakers.Success(e.name, gen)
		c.account(e.name, req, out)
		ch := make(chan Delta, 1)
		ch <- Delta{Text: out}
		close(ch)
		return ch, nil
	}

	var lastErr error
	var lastVerdict RetryVerdict
	for i := range c.attempts {
		// 每轮物理调用换新 sink（llm#263）：本轮 429 的建议只在本轮失败后的
		// 等待中可见，下一轮不再读到陈旧建议（与根包 generateRetry 同纪律）。
		callCtx := httpjson.WithRetryAfterSink(ctx)
		src, err := sc.CompleteStream(callCtx, req)
		if err == nil {
			return c.forwardStream(ctx, e, req, src, gen), nil
		}
		// 建流前失败：失败面记账（请求已发出）+ 判定（只判一次，结论外泄）。
		c.accountFailed(e.name, req)
		lastErr = err
		if ctx.Err() != nil {
			// 用户主动中止：放弃这次放行，不计失败统计。
			c.breakers.Abandon(e.name, gen)
			return nil, err
		}
		verdict := verdictOf(c.classify, err)
		lastVerdict = verdict
		if !verdict.Retryable {
			// 不可重试 → 真实失败，报一次 Failure，切下一环。
			c.breakers.Failure(ctx, e.name, gen)
			return nil, withVerdict(err, verdict)
		}
		if i+1 < c.attempts {
			// 环内重试前复查预算（与 attempt 同口径）。
			if err := c.budgetGate(); err != nil {
				c.breakers.Failure(ctx, e.name, gen)
				return nil, err
			}
			if werr := c.backoff(err).Wait(callCtx, i+1, err); werr != nil {
				c.breakers.Failure(ctx, e.name, gen)
				return nil, werr
			}
			continue
		}
		break
	}
	// 重试耗尽：报一次 Failure（解除半开探测占位含在内）。
	c.breakers.Failure(ctx, e.name, gen)
	return nil, withVerdict(lastErr, lastVerdict)
}

// forwardStream 转发源流到消费方，并在流收尾处收口记账与熔断。
//
// 收口三态：
//   - 源通道关闭（正常收尾）→ 熔断 Success + 预算/成本记账（按累计文本计量）；
//   - 终态错误（Delta.Err 非 nil）→ 熔断 Failure + 失败面记账，错误以
//     Delta{Err} 交出（**已转发的增量对消费方可见**——半截输出不该被吞掉）；
//   - ctx 取消 → 熔断 Abandon（用户主动中止不该把模型推向熔断）。
//
// 转发协程用 async.GoSafe（panic 被收编，不裸 go func——仓内纪律）。
func (c *Chain) forwardStream(ctx context.Context, e chainEntry, req Request, src <-chan Delta, gen uint64) <-chan Delta {
	out := make(chan Delta)
	async.GoSafe(func() {
		defer close(out)
		var sb strings.Builder
		for {
			select {
			case d, ok := <-src:
				if !ok {
					// 源流正常收尾：成功收口。
					c.breakers.Success(e.name, gen)
					c.account(e.name, req, sb.String())
					return
				}
				if d.Err != nil {
					// 终态错误：已收增量保持可见，错误在此交出。
					c.accountFailed(e.name, req)
					c.breakers.Failure(ctx, e.name, gen)
					sendDelta(ctx, out, Delta{Err: d.Err})
					return
				}
				sb.WriteString(d.Text)
				if !sendDelta(ctx, out, d) {
					// 消费方不再收（ctx 取消）：放弃本次放行。
					c.breakers.Abandon(e.name, gen)
					return
				}
			case <-ctx.Done():
				c.breakers.Abandon(e.name, gen)
				return
			}
		}
	})
	return out
}

// sendDelta 转发一段增量；ctx 取消时放弃（返回 false）。
func sendDelta(ctx context.Context, out chan<- Delta, d Delta) bool {
	select {
	case out <- d:
		return true
	case <-ctx.Done():
		return false
	}
}

// compile-time 断言：流式扩展接口满足窄接口的基本面（宿主实现 StreamCompleter
// 即自动满足 Completer——本接口内嵌 Completer）。
var _ Completer = (StreamCompleter)(nil)
