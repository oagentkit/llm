package conformance

// 流式契约套件的仓内验证（llm#258）：
//
//   - 正对照：conformance 自带的全合规流式桩跑完整流式套件，必须全绿；
//   - 负对照：故意违规的流式桩必须被判红（证明套件有牙齿）；
//   - llmtest 侧：eino 的 Stream 桩（llmtest.Model）经适配后跑同一套件，
//     必须全绿——「桩已就位」与「套件真的在跑流式契约」两件事同时被证。

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/oagentkit/llm/llmtest"
	"github.com/oagentkit/llm/port"
	"github.com/oekit/concurrency/async"
)

// TestConformanceStream 正对照：全合规流式桩跑完整流式套件，必须全绿。
func TestConformanceStream(t *testing.T) {
	RunStream(t, NewFakeStreamFactory())
}

// TestStreamNegativeControl 负对照：违规流式桩吞掉中途错误——套件必须判红。
//
// 验证方式（与既有非流式负对照同法：不靠子测试变红，靠同一场景的结论差异）：
// 违规桩在流中途失败时静默收场 ⇒ 消费方拿不到终态错误 ⇒ 半截输出被当成
// 完整输出（这正是 stream_midstream_error_visible 要抓的违规点）。
func TestStreamNegativeControl(t *testing.T) {
	bad := NewBadStreamFactory()(StreamBehavior{
		Deltas:         []string{"半截"},
		Err:            &port.StatusError{Status: 500},
		ErrAfterDeltas: 1,
	})
	badChain := port.NewChain(port.WithCompleter("bad", bad))

	ch, err := badChain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err != nil {
		t.Fatalf("建流不应失败: %v", err)
	}
	text, _, serr := drainStream(ch)
	if serr != nil {
		t.Fatalf("违规桩不应交出终态错误（它吞掉了）——负对照失效: %v", serr)
	}
	if text != "半截" {
		t.Fatalf("违规桩应静默收场（只剩半截）, got %q", text)
	}

	// 正对照：合规桩在同一场景下必须交出可分类的终态错误。
	good := NewFakeStreamFactory()(StreamBehavior{
		Deltas:         []string{"半截"},
		Err:            &port.StatusError{Status: 500},
		ErrAfterDeltas: 1,
	})
	goodChain := port.NewChain(port.WithCompleter("good", good))
	ch2, err := goodChain.CompleteStream(context.Background(), port.Request{Prompt: "conformance"})
	if err != nil {
		t.Fatalf("建流不应失败: %v", err)
	}
	_, _, serr2 := drainStream(ch2)
	if serr2 == nil {
		t.Fatal("合规桩必须以终态错误收场（这是套件要抓的违规点的反面）")
	}
	var se *port.StatusError
	if !errors.As(serr2, &se) {
		t.Fatalf("终态错误必须可分类, got %v", serr2)
	}
}

// TestConformanceStreamWithLLMTest llmtest 的 eino Stream 桩跑同一套流式契约。
//
// 适配器把 eino 的 schema.Message 流转成 port.Delta 流（eino 只进测试二进制：
// port 与 conformance 都不引 eino——窄接口层的依赖面不能被契约套件撑破）。
func TestConformanceStreamWithLLMTest(t *testing.T) {
	RunStream(t, llmtestStreamFactory)
}

// llmtestStreamFactory 用 llmtest.Model（eino 桩）构造流式 Completer。
func llmtestStreamFactory(b StreamBehavior) port.StreamCompleter {
	return &llmtestStreamCompleter{
		model: &llmtest.Model{
			Script: []llmtest.Resp{{
				Deltas:   b.Deltas,
				Err:      b.Err,
				ErrAfter: b.ErrAfterDeltas,
			}},
			RepeatLast: true,
		},
		delay: b.Delay,
	}
}

// llmtestStreamCompleter llmtest.Model → port.StreamCompleter 的适配器。
type llmtestStreamCompleter struct {
	model *llmtest.Model
	// delay 逐帧之间的延迟（流中途变慢的注入点；与套件的 StreamBehavior 同面）。
	delay time.Duration
}

func (c *llmtestStreamCompleter) Complete(ctx context.Context, req port.Request) (string, error) {
	out, err := c.model.Generate(ctx, llmMsgs(req))
	if err != nil {
		return "", err
	}
	return out.Content, nil
}

func (c *llmtestStreamCompleter) CompleteStream(ctx context.Context, req port.Request) (<-chan port.Delta, error) {
	sr, err := c.model.Stream(ctx, llmMsgs(req))
	if err != nil {
		return nil, err
	}
	ch := make(chan port.Delta)
	async.GoSafe(func() {
		defer close(ch)
		defer sr.Close()
		for {
			msg, rerr := sr.Recv()
			if errors.Is(rerr, io.EOF) {
				return
			}
			if rerr != nil {
				sendStreamDelta(ctx, ch, port.Delta{Err: rerr})
				return
			}
			if c.delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.delay):
				}
			}
			if !sendStreamDelta(ctx, ch, port.Delta{Text: msg.Content}) {
				return
			}
		}
	})
	return ch, nil
}

// llmMsgs 把窄接口请求转成 eino 消息列（桩只关心文本）。
func llmMsgs(req port.Request) []*schema.Message {
	return []*schema.Message{{Role: schema.User, Content: req.Prompt}}
}
