package port

// llm#305：RecordPriced / RecordPricedCached 标记 PricePriced + MatchExact
// 但 PriceKey 恒空，违反 CostRecord 字段契约（exact 表示命中价表精确键）。
// 修复：手工定价使用独立匹配状态 MatchManual（manual），PriceKey 保持为空。

import "testing"

func TestRecordPricedManualMatchKind_Issue305(t *testing.T) {
	ct := NewCostTracker()
	ct.RecordPriced("custom-model", "stage", 100, 0, Price{InputPerM: 1})
	ct.RecordPricedCached("custom-model-2", "stage", 100, 10, 5, Price{InputPerM: 1})
	for i, r := range ct.Records() {
		if r.PriceStatus != PricePriced {
			t.Fatalf("记录[%d] 显式定价应为 PricePriced，实际 %v", i, r.PriceStatus)
		}
		if r.PriceMatched != MatchManual {
			t.Fatalf("记录[%d] 显式定价匹配状态应为 manual（MatchManual），实际 %q", i, r.PriceMatched)
		}
		if r.PriceKey != "" {
			t.Fatalf("记录[%d] 手工定价无价表命中键，PriceKey 应为空，实际 %q", i, r.PriceKey)
		}
		if r.PriceMatched == MatchExact {
			t.Fatalf("记录[%d] 手工定价不得宣称 MatchExact（未命中价表）", i)
		}
	}

	// 价表命中路径保持原契约：exact / normalized 必有命中键。
	auto := NewCostTracker()
	auto.RecordAuto("mimo-v2.5-pro", "stage", 100, 0)
	rec := auto.Records()[0]
	if rec.PriceStatus != PricePriced || rec.PriceMatched != MatchExact || rec.PriceKey == "" {
		t.Fatalf("价表精确命中契约被破坏: status=%v matched=%q key=%q", rec.PriceStatus, rec.PriceMatched, rec.PriceKey)
	}
}
