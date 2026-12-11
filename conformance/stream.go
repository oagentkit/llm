package conformance

// 流式契约套件（llm#258）——port.Completer 契约套件的**流式形态**。
//
// 此前七个子测试全非流式：llmtest 已有 Stream 桩（eino 侧），套件却无任何
// 流式场景 ⇒ 流式链路零契约——「流中途 ctx cancel / provider 断流 / 错误与
// 已收 Delta 的可见性」这些高频真实形态没有执行面，两条路径（eino 原生路径
// 与窄接口路径）的流式语义一致性也没有执行面。
//
// 本文件新增流式子测试组：非流式组的七条语义在流式形态下逐条对应，另加三条
// 流式特有语义（增量可见性 / 中途错误不静默切环 / ctx cancel 收场）。
//
// 依赖纪律：本包**不引 eino**——宿主拿它校验自己的 Completer，eino 正是他们
// 要避开的依赖（eino 侧的 llmtest Stream 桩满足同一契约的证据见本包的测试
// 文件，eino 只进测试二进制）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/oagentkit/llm/port"
	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/breaker"
)

// StreamBehavior 描述一个流式 Completer 在测试场景中应表现出的行为。
//
// 与非流式的 Behavior 同构（Output/Err），另加流式特有的三面：Deltas（逐段
// 增量）、ErrAfterDeltas（中途错误位）、Delay（逐段之间的延迟）。
type StreamBehavior struct {
	// Deltas 成功时逐段吐出的增量（按序）。
	Deltas []string
	// Err 非空时本次调用失败。
	//
	// ErrAfterDeltas == 0 ⇒ **建流前**失败（链应切下一环）；
	// ErrAfterDeltas > 0 ⇒ 吐完前 N 段增量后以本错误作为**终态错误**终止流
	//（已吐出的增量对消费方可见）。
	Err error
	// ErrAfterDeltas 中途错误位（>0 时生效）。
	ErrAfterDeltas int
	// Delay 逐段增量之间的延迟（流中途变慢的注入点；0 = 不延迟）。
	Delay time.Duration
}

// StreamFactory 按 StreamBehavior 构造流式 Completer。
//
// 套件每个子测试调用一次，被测实现应在其中返回自己的 Completer 实例
// （资源由调用方在 factory 内经 t.Cleanup 清理）。
type StreamFactory func(b StreamBehavior) port.StreamCompleter

// RunStream 跑完整流式契约场景（任何子测试失败即实现违反契约）。
//
// 每个子测试覆盖一条必须跨实现一致的语义（与非流式组逐条对应）：
//
//  1. stream_deltas_ordered            增量按序可见，拼接等于期望输出
//  2. stream_fallback_reason_classifiable 建流前失败 → 切下一环，末跳错误可分类
//  3. stream_budget_precheck_before_call 预算判定必须在调用前
//  4. stream_classifier_ctx_cancel     ctx 取消错误必须判不可重试
//  5. stream_classifier_ctx_timeout    ctx 超时错误必须判不可重试
//  6. stream_classifier_retryable      非 ctx 错误默认可重试
//  7. stream_empty_chain_sentinel      空链返回 ErrEmptyChain
//  8. stream_circuit_open_sentinel     熔断打开返回 ErrCircuitOpen
//
// 外加三条流式特有语义：
//
//  9. stream_midstream_error_visible     流中途失败：已收增量可见 + 终态错误可分类
//  10. stream_midstream_error_no_fallback 流中途失败不得静默切下一环
//  11. stream_ctx_cancel_closes           ctx 取消于流中途 → 流及时收场
func RunStream(t *testing.T, factory StreamFactory) {
	t.Helper()

	t.Run("stream_deltas_ordered", func(t *testing.T) { runStreamDeltas(t, factory) })
	t.Run("stream_fallback_reason_classifiable", func(t *testing.T) { runStreamFallback(t, factory) })
	t.Run("stream_budget_precheck_before_call", func(t *testing.T) { runStreamBudget(t, factory) })
	t.Run("stream_classifier_ctx_cancel", func(t *testing.T) { runStreamClassifier(t, factory, context.Canceled) })
	t.Run("stream_classifier_ctx_timeout", func(t *testing.T) { runStreamClassifier(t, factory, context.DeadlineExceeded) })
	t.Run("stream_classifier_retryable", func(t *testing.T) { runStreamClassifier(t, factory, errors.New("transient")) })
	t.Run("stream_empty_chain_sentinel", func(t *testing.T) { runStreamEmptyChain(t) })
	t.Run("stream_circuit_open_sentinel", func(t *testing.T) { runStreamCircuit(t, factory) })
	t.Run("stream_midstream_error_visible", func(t *testing.T) { runStreamMidErr(t, factory) })
	t.Run("stream_midstream_error_no_fallback", func(t *testing.T) { runStreamNoFallback(t, factory) })
	t.Run("stream_ctx_cancel_closes", func(t *testing.T) { runStreamCtxCancel(t, factory) })
}

// drainStream 排空一条流，返回（累计文本, 增量段数, 终态错误）。
//
// 排空是消费方的纪律（链的转发协程读到源通道关闭为止）——测试里必须排空，
// 否则链的转发协程悬挂。
func drainStream(ch <-chan port.Delta) (string, int, error) {
	var sb strings.Builder
	var err error
	n := 0
	for d := range ch {
		if d.Err != nil {
			err = d.Err
			continue
		}
		sb.WriteString(d.Text)
		n++
	}
	return sb.String(), n, err
}

// runStreamDeltas 场景 1：增量按序可见，拼接等于期望输出。
func runStreamDeltas(t *testing.T, factory StreamFactory) {
	t.Helper()
	c := factory(StreamBehavior{Deltas: []string{"he", "llo", " world"}})
	chain := port.NewChain(port.WithCompleter("test", c))

	ch, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err != nil {
		t.Fatalf("流式调用应成功建流: %v", err)
	}
	text, n, serr := drainStream(ch)
	if serr != nil {
		t.Fatalf("流应以正常收尾结束, got %v", serr)
	}
	if text != "hello world" {
		t.Fatalf("增量拼接应等于期望输出, got %q", text)
	}
	if n != 3 {
		t.Fatalf("增量段数应与脚本一致, got %d", n)
	}
}

// runStreamFallback 场景 2：建流前失败 → 切下一环，末跳错误可分类。
//
// 链上两环先后在建流前失败（429 限流 → 500 服务端故障），断言：
//   - 两环均被调用（降级确实发生，不是静默吞掉第一跳）；
//   - 出链错误可分类——errors.As 能穿透到 StatusError。
func runStreamFallback(t *testing.T, factory StreamFactory) {
	t.Helper()
	var calls1, calls2 int
	c1 := &recordingStreamCompleter{
		inner: factory(StreamBehavior{Err: &port.StatusError{Status: 429}}),
		calls: &calls1,
	}
	c2 := &recordingStreamCompleter{
		inner: factory(StreamBehavior{Err: &port.StatusError{Status: 500}}),
		calls: &calls2,
	}
	chain := port.NewChain(
		port.WithCompleter("first", c1),
		port.WithCompleter("second", c2),
	)

	_, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err == nil {
		t.Fatal("两环均失败时链应返回错误")
	}
	if calls1 != 1 {
		t.Fatalf("第一环应被调用恰 1 次, got %d", calls1)
	}
	if calls2 != 1 {
		t.Fatalf("第二环应被调用恰 1 次, got %d", calls2)
	}
	var se *port.StatusError
	if !errors.As(err, &se) {
		t.Fatalf("出链错误必须可分类（errors.As 应穿透到 StatusError）, got %v", err)
	}
	if se.Status != 500 {
		t.Fatalf("末跳错误应为 StatusError{Status:500}, got %d", se.Status)
	}
}

// runStreamBudget 场景 3：预算判定必须在调用前。
//
// 预算耗尽时 CompleteStream 必须返回 ErrBudgetExhausted 且 Completer 零调用。
func runStreamBudget(t *testing.T, factory StreamFactory) {
	t.Helper()
	var calls int
	inner := factory(StreamBehavior{Deltas: []string{"ok"}})
	c := &recordingStreamCompleter{inner: inner, calls: &calls}
	chain := port.NewChain(
		port.WithCompleter("test", c),
		port.WithBudget(&exhaustedBudget{}),
	)

	_, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("预算耗尽必须返回 ErrBudgetExhausted, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("预算判定必须在调用前：Completer 不得被调用, got %d 次", calls)
	}
}

// runStreamClassifier 场景 4/5/6：分类结论随错误出链（llm#227 同口径）。
//
// 流式路径的分类结论与链内判定同源：ctx 取消/超时判不可重试，其余默认可重试。
func runStreamClassifier(t *testing.T, factory StreamFactory, cause error) {
	t.Helper()
	c := factory(StreamBehavior{Err: cause})
	chain := port.NewChain(port.WithCompleter("test", c))

	_, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err == nil {
		t.Fatal("Completer 返回错误时链应返回错误")
	}
	verdict, ok := port.RetryVerdictOf(err)
	if !ok {
		t.Fatal("出链错误应携带 RetryVerdict（llm#227）")
	}
	wantRetryable := !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded)
	if verdict.Retryable != wantRetryable {
		t.Fatalf("分类结论应与错误形态一致: %v → retryable=%v, want %v", cause, verdict.Retryable, wantRetryable)
	}
}

// runStreamEmptyChain 场景 7：空链 → ErrEmptyChain。
func runStreamEmptyChain(t *testing.T) {
	t.Helper()
	chain := port.NewChain()

	_, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if !errors.Is(err, port.ErrEmptyChain) {
		t.Fatalf("空链必须返回 ErrEmptyChain, got %v", err)
	}
}

// runStreamCircuit 场景 8：熔断打开 → ErrCircuitOpen。
//
// 用 WithConsecutiveFailures(1) 把阈值压到 1 次即跳开，第二次调用必须以
// ErrCircuitOpen 快速失败（不再触达 Completer）。
func runStreamCircuit(t *testing.T, factory StreamFactory) {
	t.Helper()
	c := factory(StreamBehavior{Err: errors.New("failure")})
	b := port.NewBreakers(
		breaker.WithConsecutiveFailures(1),
		breaker.WithCooldown(time.Minute),
	)
	chain := port.NewChain(
		port.WithCompleter("test", c),
		port.WithBreaker(b),
	)

	// 第一次调用：建流前失败，熔断跳开。
	_, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err == nil {
		t.Fatal("Completer 返回错误时链应返回错误")
	}

	// 第二次调用：熔断已打开，必须以 ErrCircuitOpen 快速失败。
	_, err = chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if !errors.Is(err, port.ErrCircuitOpen) {
		t.Fatalf("熔断打开必须返回 ErrCircuitOpen, got %v", err)
	}
}

// runStreamMidErr 场景 9：流中途失败 → 已收增量可见 + 终态错误可分类。
//
// 半截输出不该被吞掉：消费方必须能看到失败前已收到的增量，同时拿到一个
// 可分类的终态错误（errors.As 穿透到 StatusError）。
func runStreamMidErr(t *testing.T, factory StreamFactory) {
	t.Helper()
	c := factory(StreamBehavior{
		Deltas:         []string{"部分", "输出"},
		Err:            &port.StatusError{Status: 500},
		ErrAfterDeltas: 1,
	})
	chain := port.NewChain(port.WithCompleter("test", c))

	ch, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err != nil {
		t.Fatalf("建流不应失败（错误在流中途注入）: %v", err)
	}
	text, n, serr := drainStream(ch)
	if serr == nil {
		t.Fatal("流中途失败必须以终态错误收场")
	}
	var se *port.StatusError
	if !errors.As(serr, &se) {
		t.Fatalf("终态错误必须可分类（errors.As 应穿透到 StatusError）, got %v", serr)
	}
	if se.Status != 500 {
		t.Fatalf("终态错误应为 StatusError{Status:500}, got %d", se.Status)
	}
	if text != "部分" {
		t.Fatalf("失败前已收增量必须对消费方可见, got %q", text)
	}
	if n != 1 {
		t.Fatalf("失败前应只收到 1 段增量, got %d", n)
	}
}

// runStreamNoFallback 场景 10：流中途失败不得静默切下一环。
//
// 消费方已经看到半截输出——静默换一环会把两段内容拼在一起（重复或错序）。
// 因此中途失败必须以终态错误收场，不得切到下一环。
func runStreamNoFallback(t *testing.T, factory StreamFactory) {
	t.Helper()
	var calls2 int
	c1 := factory(StreamBehavior{
		Deltas:         []string{"半截"},
		Err:            errors.New("mid-stream failure"),
		ErrAfterDeltas: 1,
	})
	c2 := &recordingStreamCompleter{
		inner: factory(StreamBehavior{Deltas: []string{"下一环"}}),
		calls: &calls2,
	}
	chain := port.NewChain(
		port.WithCompleter("first", c1),
		port.WithCompleter("second", c2),
	)

	ch, err := chain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err != nil {
		t.Fatalf("建流不应失败: %v", err)
	}
	text, _, serr := drainStream(ch)
	if serr == nil {
		t.Fatal("流中途失败必须以终态错误收场")
	}
	if calls2 != 0 {
		t.Fatalf("流中途失败不得切下一环, 下一环被调用 %d 次", calls2)
	}
	if text != "半截" {
		t.Fatalf("已收增量必须保持可见, got %q", text)
	}
}

// runStreamCtxCancel 场景 11：ctx 取消于流中途 → 流及时收场。
//
// 取消后：流必须及时关闭（消费方不得悬挂）、不得再有增量、已收增量保持可见。
func runStreamCtxCancel(t *testing.T, factory StreamFactory) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := factory(StreamBehavior{
		Deltas: []string{"第一段", "第二段", "第三段"},
		Delay:  20 * time.Millisecond,
	})
	chain := port.NewChain(port.WithCompleter("test", c))

	ch, err := chain.CompleteStream(ctx, port.Request{Prompt: "conformance"})
	if err != nil {
		t.Fatalf("建流不应失败: %v", err)
	}

	// 收到第一段后取消：流必须及时收场。
	first, ok := <-ch
	if !ok {
		t.Fatal("应至少收到第一段增量")
	}
	if first.Text != "第一段" {
		t.Fatalf("首段增量应可见, got %q", first.Text)
	}
	cancel()

	// 收场有界：链必须在有限时间内关闭通道（不悬挂）。
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range ch {
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后流必须及时收场（通道关闭），不得悬挂")
	}
}

// recordingStreamCompleter 包装一个流式 Completer 并计数建流调用次数。
type recordingStreamCompleter struct {
	inner port.StreamCompleter
	calls *int
}

func (r *recordingStreamCompleter) Complete(ctx context.Context, req port.Request) (string, error) {
	return r.inner.Complete(ctx, req)
}

func (r *recordingStreamCompleter) CompleteStream(ctx context.Context, req port.Request) (<-chan port.Delta, error) {
	*r.calls++
	return r.inner.CompleteStream(ctx, req)
}

// fakeStreamCompleter 全合规流式 Completer（正对照）。
//
// 尊重 ctx 取消：错误原样透传（%w 语义由调用方保证——本桩直接透传原错误），
// 增量按序吐出，中途错误按脚本位注入。
type fakeStreamCompleter struct {
	behavior StreamBehavior
}

func (f *fakeStreamCompleter) Complete(ctx context.Context, req port.Request) (string, error) {
	if f.behavior.Err != nil && f.behavior.ErrAfterDeltas == 0 {
		return "", f.behavior.Err
	}
	return strings.Join(f.behavior.Deltas, ""), nil
}

func (f *fakeStreamCompleter) CompleteStream(ctx context.Context, req port.Request) (<-chan port.Delta, error) {
	b := f.behavior
	if b.Err != nil && b.ErrAfterDeltas == 0 {
		return nil, b.Err
	}
	ch := make(chan port.Delta)
	async.GoSafe(func() {
		defer close(ch)
		// ErrAfterDeltas 是「吐出多少段增量之后注入终态错误」——超出增量总长的
		// 部分视为「全部吐完后注入」（否则错误位落在循环外，终态错误发不出）。
		limit := len(b.Deltas)
		if b.ErrAfterDeltas > 0 && b.ErrAfterDeltas < limit {
			limit = b.ErrAfterDeltas
		}
		for _, d := range b.Deltas[:limit] {
			if b.Delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(b.Delay):
				}
			}
			if !sendStreamDelta(ctx, ch, port.Delta{Text: d}) {
				return
			}
		}
		if b.ErrAfterDeltas > 0 && b.Err != nil {
			sendStreamDelta(ctx, ch, port.Delta{Err: b.Err})
		}
	})
	return ch, nil
}

// sendStreamDelta 投递一段增量；ctx 取消时放弃（返回 false）。
func sendStreamDelta(ctx context.Context, ch chan<- port.Delta, d port.Delta) bool {
	select {
	case ch <- d:
		return true
	case <-ctx.Done():
		return false
	}
}

// badStreamCompleter 故意违规流式 Completer（负对照）：吞掉中途错误——
// 流静默收场，消费方看不到失败（把半截输出当完整输出）。
//
// 合规实现必须以终态错误收场（stream_midstream_error_visible 子测试判红）。
type badStreamCompleter struct {
	behavior StreamBehavior
}

func (b *badStreamCompleter) Complete(ctx context.Context, req port.Request) (string, error) {
	return "", nil
}

func (b *badStreamCompleter) CompleteStream(ctx context.Context, req port.Request) (<-chan port.Delta, error) {
	ch := make(chan port.Delta)
	async.GoSafe(func() {
		defer close(ch)
		limit := len(b.behavior.Deltas)
		if b.behavior.ErrAfterDeltas > 0 && b.behavior.ErrAfterDeltas < limit {
			limit = b.behavior.ErrAfterDeltas
		}
		for _, d := range b.behavior.Deltas[:limit] {
			if !sendStreamDelta(ctx, ch, port.Delta{Text: d}) {
				return
			}
		}
		if b.behavior.ErrAfterDeltas > 0 && b.behavior.Err != nil {
			return // 违规：吞掉终态错误，静默收场
		}
	})
	return ch, nil
}

// NewFakeStreamFactory 返回全合规流式 Factory（正对照）。
//
// 跑 conformance.RunStream(t, NewFakeStreamFactory()) 必须全绿。
func NewFakeStreamFactory() StreamFactory {
	return func(b StreamBehavior) port.StreamCompleter {
		return &fakeStreamCompleter{behavior: b}
	}
}

// NewBadStreamFactory 返回故意违规流式 Factory（负对照）。
//
// 跑 conformance.RunStream(t, NewBadStreamFactory()) 必须有子测试判红——
// 这就是套件的牙齿：违规实现逃不过契约检查。
func NewBadStreamFactory() StreamFactory {
	return func(b StreamBehavior) port.StreamCompleter {
		return &badStreamCompleter{behavior: b}
	}
}
