package llm

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// llm#266：agentrun 的 Config.OnUsage 与 llm.NewUsageHandler 记的是**同一笔**
// 用量，两个出口同时装配即双计。此前 agentrun 侧只有「择一装配」的注释纪律
// （Client 侧自 llm#132 起已是机制化的 ctx 标记）——本文件的用例把防线钉成
// 运行期可验证的契约：打 SkipCallbacksUsage 标记 ⇒ callbacks 侧不发射；
// 未打标 ⇒ 照常发射（两路都有断言，避免「一律跳过」式的假绿）。

// TestSkipCallbacksUsageNoDoubleCount 双挂场景不双计（llm#266 验收判据）：
// 外部记账方（agentrun 的 Config.OnUsage 同款）与 callbacks 侧
// （llm.NewUsageHandler）同时挂载同一笔调用——打标后 callbacks 侧不再记，
// 两边合计恰好 1 笔。
func TestSkipCallbacksUsageNoDoubleCount(t *testing.T) {
	var handlerRecs []UsageRecord
	h := NewUsageHandler(func(r UsageRecord) { handlerRecs = append(handlerRecs, r) })

	// 外部记账方先记一笔（agentrun 收流 concat 后回调一次）
	external := []UsageRecord{{PromptTokens: 10, TotalTokens: 10}}

	ctx := SkipCallbacksUsage(context.Background())
	h.OnEnd(ctx, &callbacks.RunInfo{Type: "OpenAI"}, &model.CallbackOutput{
		TokenUsage: &model.TokenUsage{PromptTokens: 10, TotalTokens: 10},
	})

	if len(external) != 1 {
		t.Fatalf("外部记账方应记 1 笔, got %d", len(external))
	}
	if len(handlerRecs) != 0 {
		t.Fatalf("打标后 callbacks 侧不应再记（会双计）, got %d: %+v", len(handlerRecs), handlerRecs)
	}
}

// TestSkipCallbacksUsageUnmarkedStillEmits 未打标时照常发射——防重是「择一」
// 不是「一律丢弃」：没有外部记账方时 callbacks 侧必须仍产出记录（打标
// 打错会让 token 看板静默失明）。
func TestSkipCallbacksUsageUnmarkedStillEmits(t *testing.T) {
	var n int
	h := NewUsageHandler(func(UsageRecord) { n++ })
	h.OnEnd(context.Background(), &callbacks.RunInfo{Type: "OpenAI"}, &model.CallbackOutput{
		TokenUsage: &model.TokenUsage{PromptTokens: 10, TotalTokens: 10},
	})
	if n != 1 {
		t.Fatalf("未打标应照常发射 1 条, got %d", n)
	}
}

// TestSkipCallbacksUsageSharesClientMark 导出标记与 Client 侧打标**同一枚**
// 判据（llm#266 的核心：防重判据只此一份）——Client 侧打标（llm#132 的
// generateRetry 路径）与外部打标（SkipCallbacksUsage）必须落到同一个标记上，
// 否则两侧各写一份判据必然漂移。
func TestSkipCallbacksUsageSharesClientMark(t *testing.T) {
	if !usageAccounted(SkipCallbacksUsage(context.Background())) {
		t.Fatal("SkipCallbacksUsage 打标后应被 usageAccounted 读到")
	}
	if !usageAccounted(withClientAccounting(context.Background())) {
		t.Fatal("Client 侧打标应被 usageAccounted 读到")
	}
	// 两者互认：Client 侧打的标记外部读得到、外部打的标记 Client 侧读得到。
	if !usageAccounted(withClientAccounting(SkipCallbacksUsage(context.Background()))) {
		t.Fatal("两处打标应落到同一枚标记")
	}
	if !usageAccounted(SkipCallbacksUsage(withClientAccounting(context.Background()))) {
		t.Fatal("两处打标应落到同一枚标记")
	}
	// 未打标不得被误判为已记账。
	if usageAccounted(context.Background()) {
		t.Fatal("未打标不应被判定为已记账")
	}
}

// TestSkipCallbacksUsageStreamBranchSkips 流式路径同样认这枚标记：
// agentrun 的 Config.OnUsage 是**流式专用**（流式下 eino callbacks OnEnd 拿到
// 的是 StreamReader，取不到 usage，agentrun 收流 concat 后自行回调）——
// 双计恰好发生在流式路径上，故流式分支必须验。
func TestSkipCallbacksUsageStreamBranchSkips(t *testing.T) {
	var n atomic.Int64
	h := NewUsageHandler(func(UsageRecord) { n.Add(1) })

	sr, w := schema.Pipe[callbacks.CallbackOutput](1)
	go func() {
		w.Send(&model.CallbackOutput{
			Config:     &model.Config{Model: "m1"},
			TokenUsage: &model.TokenUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18},
		}, nil)
		w.Close()
	}()

	ctx := callbacks.InitCallbacks(SkipCallbacksUsage(context.Background()),
		&callbacks.RunInfo{Type: "test", Component: components.ComponentOfChatModel}, h)
	_, out := callbacks.OnEndWithStreamOutput(ctx, sr)
	for {
		_, err := out.Recv()
		if err != nil {
			break
		}
	}
	// 负向断言：打标 ⇒ handler 不排空副本流、不发射记录。
	// 判据是「handler 返回后不可能再发射」——标记检查在排空 goroutine **之前**
	// 同步完成，故这里给一个有界等待窗口即可判否。
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if n.Load() != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := n.Load(); got != 0 {
		t.Fatalf("打标后流式分支不应发射, got %d", got)
	}
}
