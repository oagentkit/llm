package llm

import (
	"context"
	"testing"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// CacheWriteTokens 透传回归（eino v0.9.21 起 schema.PromptTokenDetails 新增
// CacheWriteTokens——缓存**写入**与命中（CachedTokens）单价不同，成本模型
// 需要分列）：两处映射点（callbacks 侧 recordFromUsage / Client 侧
// accountTokens）都必须带上，不得静默丢维。

func TestRecordFromUsageCarriesCacheWriteTokens(t *testing.T) {
	rec := recordFromUsage(context.Background(), &callbacks.RunInfo{Type: "m"},
		&model.TokenUsage{
			PromptTokens:     100,
			CompletionTokens: 7,
			TotalTokens:      107,
			PromptTokenDetails: model.PromptTokenDetails{
				CachedTokens:     60,
				CacheWriteTokens: 20,
			},
		}, "stop")
	if rec.CachedTokens != 60 {
		t.Fatalf("CachedTokens = %d, want 60", rec.CachedTokens)
	}
	if rec.CacheWriteTokens != 20 {
		t.Fatalf("CacheWriteTokens = %d, want 20（v0.9.21 新维度不得丢弃）", rec.CacheWriteTokens)
	}
}

func TestAccountTokensCarriesCacheWriteTokens(t *testing.T) {
	var recs []UsageRecord
	c := &Client{ModelName: "m", OnUsageDetailed: func(_ string, r UsageRecord) { recs = append(recs, r) }}
	out := &schema.Message{ResponseMeta: &schema.ResponseMeta{
		Usage: &schema.TokenUsage{
			PromptTokens:     100,
			CompletionTokens: 7,
			TotalTokens:      107,
			PromptTokenDetails: schema.PromptTokenDetails{
				CachedTokens:     60,
				CacheWriteTokens: 20,
			},
		},
		FinishReason: "stop",
	}}
	c.accountTokens("R1", nil, out, true)
	if len(recs) != 1 {
		t.Fatalf("应恰好一条详细记录：got %d", len(recs))
	}
	if recs[0].CacheWriteTokens != 20 {
		t.Fatalf("Client 路径 CacheWriteTokens = %d, want 20", recs[0].CacheWriteTokens)
	}
	// 端点不回传 token details 时为 0（零行为，存量不受影响）。
	recs = nil
	out2 := &schema.Message{ResponseMeta: &schema.ResponseMeta{
		Usage: &schema.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}}
	c.accountTokens("R1", nil, out2, true)
	if recs[0].CacheWriteTokens != 0 || recs[0].CachedTokens != 0 {
		t.Fatalf("未回传 details 时缓存两维应恒 0：%+v", recs[0])
	}
}
