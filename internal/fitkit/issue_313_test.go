package fitkit

// llm#313 回归：CoalesceDropNotes 只按 strings.Contains(Content, marker)
// 识别注记、不区分来源——复述注记文案的 assistant 消息与真实注记相邻时被
// 整条替换删除。修复：只认 assistant 角色 + 注记模板形态。

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestCoalesceDropNotesKeepsQuotingAssistant_Issue313(t *testing.T) {
	quote := &schema.Message{Role: schema.Assistant,
		Content: "我注意到上一轮的注记 " + GroupDropNote + "，现在重新调用工具。"}
	msgs := []*schema.Message{
		quote,
		{Role: schema.Assistant, Content: GroupDropNote},
		{Role: schema.Assistant, Content: GroupDropNote},
	}
	out, saved := CoalesceDropNotes(msgs)
	if saved <= 0 {
		t.Fatalf("两条真实相邻注记应合并节省 rune，saved=%d", saved)
	}
	if len(out) != 2 {
		t.Fatalf("输出应为 引用消息 + 一条汇总注记（2 条），got %d", len(out))
	}
	if out[0] == nil || out[0].Content != quote.Content {
		t.Fatalf("复述注记的 assistant 消息不得被吞：out[0]=%+v", out[0])
	}
	if !isGroupDropNote(out[1]) || !strings.Contains(out[1].Content, "早期 2 轮") {
		t.Fatalf("合并后的汇总注记形态不对：%q", out[1].Content)
	}
}

func TestCoalesceDropNotesOnlyAssistantNoteShape_Issue313(t *testing.T) {
	// 非 assistant 角色即使正文等于注记原文也不算注记（不并入、不删除）。
	userSame := &schema.Message{Role: schema.User, Content: GroupDropNote}
	msgs := []*schema.Message{
		{Role: schema.Assistant, Content: GroupDropNote},
		userSame,
		{Role: schema.Assistant, Content: GroupDropNote},
	}
	out, saved := CoalesceDropNotes(msgs)
	if saved != 0 || len(out) != len(msgs) {
		t.Fatalf("被 user 消息隔开的注记不得合并/删除：saved=%d len=%d", saved, len(out))
	}
	if !isGroupDropNote(&schema.Message{Role: schema.Assistant, Content: GroupDropNote}) {
		t.Fatal("单组丢弃注记原文应识别为注记")
	}
	if !isGroupDropNote(&schema.Message{Role: schema.Assistant, Content: "[早期 12 轮工具调用已整体丢弃以适配上下文窗口：" + GroupDropMarker + "]"}) {
		t.Fatal("合并汇总注记形态应识别为注记")
	}
	if isGroupDropNote(quoteNoteMessage()) {
		t.Fatal("复述注记文案的 assistant 消息不得识别为注记")
	}
}

func quoteNoteMessage() *schema.Message {
	return &schema.Message{Role: schema.Assistant, Content: "注记 " + GroupDropNote + " 已引用"}
}
