package port

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestWithRetriesExcludesFirstAttempt 重试次数口径钉死（llm#265）：
// port.WithRetries 是「重试次数（**不含首次**）」——配 3 → 最多 4 次物理调用
// （与 llm.ResilientConfig.RetriesPerModel 同口径；与 llm.Client.MaxRetries
// 的「尝试次数（含首次）」口径不同）。
func TestWithRetriesExcludesFirstAttempt(t *testing.T) {
	f := &fakeCompleter{err: errors.New("临时故障")}
	chain := NewChain(
		WithCompleter("a", f),
		WithRetries(3),
		WithBackoff(time.Millisecond, 2*time.Millisecond),
	)
	if _, err := chain.Complete(context.Background(), Request{Prompt: "hi"}); err == nil {
		t.Fatal("应失败")
	}
	if f.calls != 4 {
		t.Fatalf("WithRetries(3) = 重试 3 次 + 首次 1 次 = 4 次调用，实际 %d", f.calls)
	}
}
