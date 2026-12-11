package llmtest

// llm#259：Resp 的延迟注入字段（Delay）——超时/慢响应路径可确定性测试，
// 不必裸 time.Sleep。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
)

// TestRespDelayZeroValueNoDelay_Issue259 零值兼容：未设 Delay 的条目**不**
// 延迟（零值 = 不注入，既有脚本逐字行为不变）。
func TestRespDelayZeroValueNoDelay_Issue259(t *testing.T) {
	m := &Model{Script: []Resp{{Content: "ok"}}}
	start := time.Now()
	out, err := m.Generate(context.Background(), msgs("hi"))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Generate 应成功: %v", err)
	}
	if out.Content != "ok" {
		t.Fatalf("输出应为 ok, got %q", out.Content)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("零值 Delay 不得引入延迟, elapsed=%v", elapsed)
	}
}

// TestRespDelayInjected_Issue259 延迟注入生效：设了 Delay 的条目先延迟再出结果。
func TestRespDelayInjected_Issue259(t *testing.T) {
	m := &Model{Script: []Resp{{Content: "slow", Delay: 60 * time.Millisecond}}}
	start := time.Now()
	out, err := m.Generate(context.Background(), msgs("hi"))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Generate 应成功: %v", err)
	}
	if out.Content != "slow" {
		t.Fatalf("输出应为 slow, got %q", out.Content)
	}
	if elapsed < 60*time.Millisecond {
		t.Fatalf("应至少延迟 60ms, elapsed=%v", elapsed)
	}
}

// TestRespDelayCtxTimeout_Issue259 超时用例范例（确定性，不裸 sleep）：
// 延迟注入 + ctx 超时 ⇒ 本次调用以 ctx 错误收场，且**不等满延迟**。
//
// 这正是此前只能裸 sleep 的路径：慢响应 + 超时 → 测「中途变慢」而非
// 「构造一个已超时的 ctx」。
func TestRespDelayCtxTimeout_Issue259(t *testing.T) {
	m := &Model{Script: []Resp{{Content: "never", Delay: 5 * time.Second}}}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := m.Generate(ctx, msgs("hi"))
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("延迟期间 ctx 超时应以 DeadlineExceeded 收场, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("ctx 超时后不得等满延迟（5s）, elapsed=%v", elapsed)
	}
}

// TestRespDelayStreamPath_Issue259 Stream 路径同样吃延迟注入（同一脚本序）。
func TestRespDelayStreamPath_Issue259(t *testing.T) {
	m := &Model{Script: []Resp{{Content: "slow-stream", Delay: 60 * time.Millisecond}}}
	start := time.Now()
	sr, err := m.Stream(context.Background(), msgs("hi"))
	if err != nil {
		t.Fatalf("Stream 应成功: %v", err)
	}
	defer sr.Close()
	msg, rerr := sr.Recv()
	elapsed := time.Since(start)
	if rerr != nil {
		t.Fatalf("取帧应成功: %v", rerr)
	}
	if msg.Content != "slow-stream" {
		t.Fatalf("帧内容应为 slow-stream, got %q", msg.Content)
	}
	if elapsed < 60*time.Millisecond {
		t.Fatalf("Stream 路径也应吃延迟注入, elapsed=%v", elapsed)
	}
}

// TestRespDelayCtxCancelStream_Issue259 Stream 路径的延迟同样可被 ctx 打断。
func TestRespDelayCtxCancelStream_Issue259(t *testing.T) {
	m := &Model{Script: []Resp{{Content: "never", Delay: 5 * time.Second}}}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	_, err := m.Stream(ctx, msgs("hi"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("延迟期间 ctx 超时应以 DeadlineExceeded 收场, got %v", err)
	}
}

// msgs 构造单条用户消息（桩只关心文本）。
func msgs(text string) []*schema.Message {
	return []*schema.Message{{Role: schema.User, Content: text}}
}
