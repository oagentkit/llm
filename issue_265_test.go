package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/oagentkit/llm/llmtest"
)

// TestRetryCountSemanticsAcrossFaces 三处「重试次数」口径钉死（llm#265）：
//
//   - Client.MaxRetries 是「尝试次数（**含首次**）」：配 3 → 最多 3 次物理请求；
//   - ResilientConfig.RetriesPerModel 是「重试次数（**不含首次**）」：配 3 → 最多 4 次。
//
// 三处字段级文档各自正确，错位在跨面语义——装配层把同一份「重试次数」映射到
// 不同 Generator 时（StageRouter 混装 Client/Resilient 是官方推荐形态）尝试数
// 静默漂移。本用例把两个口径分别钉死，让文档互指有可执行的对照面；
// 语义统一（改 MaxRetries 为不含首次）属 BREAKING 变更，未落地。
func TestRetryCountSemanticsAcrossFaces(t *testing.T) {
	t.Run("Client.MaxRetries 含首次", func(t *testing.T) {
		m := &llmtest.Model{
			Script:     []llmtest.Resp{{Err: errors.New("500 internal server error")}},
			RepeatLast: true,
		}
		c := NewClient(m, "m", nil)
		c.MaxRetries = 3
		c.BaseDelay = time.Millisecond
		c.MaxDelay = 2 * time.Millisecond
		if _, err := c.Generate(context.Background(), "T", msgs("hi")); err == nil {
			t.Fatal("持续失败应报错")
		}
		if m.Calls != 3 {
			t.Fatalf("MaxRetries=3 是尝试次数（含首次）→ 应发 3 次请求，got %d", m.Calls)
		}
	})

	t.Run("Resilient.RetriesPerModel 不含首次", func(t *testing.T) {
		p1 := newFakeProvider("primary", llmtest.Resp{Err: errors.New("500 internal server error")})
		p2 := newFakeProvider("fallback", llmtest.Resp{Content: "fallback-ok"})
		r, err := NewResilient(NewFallbackChain(p1, p2),
			ResilientConfig{RetriesPerModel: 3, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Generate(context.Background(), "R1", msgs("hi"))
		if err != nil {
			t.Fatalf("主模型重试耗尽后应降级到备模型: %v", err)
		}
		if out.Content != "fallback-ok" {
			t.Fatalf("应降级到备模型输出，got %q", out.Content)
		}
		if got := p1.ModelValue.(*llmtest.Model).Calls; got != 4 {
			t.Fatalf("RetriesPerModel=3 是重试次数（不含首次）→ 主模型应发 4 次请求，got %d", got)
		}
	})
}
