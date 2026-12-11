package llm

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/oekit/concurrency/async"
)

// TestUsageHandlerStreamPanicAttribution 流收场 goroutine 的 panic 归因
// （llm#264）：panic 上报必须携带**调用方的请求 ctx**（值可见）与**任务标签**
// ——此前 async.GoSafe 的上报 ctx 是 Background、无标签，panic 归因退化成
// 裸栈解析（排障只剩一坨栈）。
func TestUsageHandlerStreamPanicAttribution(t *testing.T) {
	type ctxKey struct{}

	var (
		mu       sync.Mutex
		gotCtx   context.Context
		gotTask  string
		gotValue any
		gotPanic any
	)
	async.SetPanicHandler(func(ctx context.Context, r any, _ []byte) {
		mu.Lock()
		defer mu.Unlock()
		gotCtx, gotTask, gotValue, gotPanic = ctx, async.TaskFromContext(ctx), ctx.Value(ctxKey{}), r
	})
	defer async.SetPanicHandler(nil) // 还原缺省 handler

	// 一帧带 usage 的流：排空后触发 onRecord（此处故意 panic）
	sr, w := schema.Pipe[callbacks.CallbackOutput](1)
	go func() {
		w.Send(&model.CallbackOutput{
			Config:     &model.Config{Model: "m1"},
			TokenUsage: &model.TokenUsage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
		}, nil)
		w.Close()
	}()

	h := NewUsageHandler(func(UsageRecord) { panic("boom-usage-stream") })
	ctx := context.WithValue(context.Background(), ctxKey{}, "req-42")
	ctx = callbacks.InitCallbacks(ctx,
		&callbacks.RunInfo{Type: "test", Component: components.ComponentOfChatModel}, h)
	// 触发流式收场分支（返回流由 handler 侧排空并关闭）
	callbacks.OnEndWithStreamOutput(ctx, sr)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := gotPanic != nil
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPanic == nil {
		t.Fatal("流收场 goroutine 的 panic 应被 async 收编并上报")
	}
	if !strings.Contains(panicText(gotPanic), "boom-usage-stream") {
		t.Fatalf("上报的 panic 值应为原始 panic，got %v", gotPanic)
	}
	if gotTask != "llm.usage_stream" {
		t.Fatalf("panic 上报应携带任务标签，got %q", gotTask)
	}
	if gotValue != "req-42" {
		t.Fatalf("panic 上报应携带请求 ctx 的值，got %v", gotValue)
	}
	if gotCtx == nil {
		t.Fatal("panic 上报必须携带 ctx")
	}
}

// panicText panic 值取文本（panic 可能是 error 或 string）。
func panicText(v any) string {
	switch e := v.(type) {
	case error:
		return e.Error()
	case string:
		return e
	default:
		return ""
	}
}
