package wrap

// 回归（llm#332）：NewRateModel 只判 limiter == nil——typed-nil Waiter 绕过
// 直通，首次 Generate/Stream 在 Wait 上 nil 指针解引用 panic。

import (
	"context"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/oagentkit/llm"
)

// typedNilWaiter 嵌入 llm.Waiter 的 nil 指针壳：调用 Wait 会 panic。
type typedNilWaiter struct{ llm.Waiter }

// TestRateModelTypedNilWaiter_Issue332 typed-nil 与 nil 同口径直通，且直构路径
// 的 Wait 判据同样安全。
func TestRateModelTypedNilWaiter_Issue332(t *testing.T) {
	inner := &fakeChatModel{}
	var nw *typedNilWaiter
	if got := NewRateModel(inner, nw); got != model.BaseChatModel(inner) {
		t.Fatalf("typed-nil limiter 应返回原对象（零开销直通），实得 %T", got)
	}
	if _, err := NewRateModel(inner, nw).Generate(context.Background(), []*schema.Message{bigTool(schema.User, 10)}); err != nil {
		t.Fatalf("直通路径 Generate 不应失败: %v", err)
	}
	// 导出 struct 字段直构路径：wait 也必须把 typed-nil 判为直通。
	rm := &RateModel{BaseChatModel: inner, Limiter: nw}
	if _, err := rm.Generate(context.Background(), []*schema.Message{bigTool(schema.User, 10)}); err != nil {
		t.Fatalf("直接构造 RateModel 时 typed-nil 也不得 panic，实得: %v", err)
	}
}
