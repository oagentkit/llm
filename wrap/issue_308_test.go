package wrap

// llm#308 回归：L2 截断只改 Content 却按整条消息回冲 total——多模态 user
// 消息（体量在文本部件里、Content 为空）产生幽灵节省：FitMessages 谎报已入窗，
// 实发仍超限甚至变大。修复：截可计费文本体，并用 llm.MsgRuneCount 同源回冲。

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm"
)

func TestL2PhantomSavingsWithMultiContent_Issue308(t *testing.T) {
	huge := strings.Repeat("汉", 10000) // 10000 rune，全在多模态文本部件里
	msgs := []*schema.Message{
		schema.UserMessage("hi"),
		{Role: schema.User, Content: "", UserInputMultiContent: []schema.MessageInputPart{
			{Type: schema.ChatMessagePartTypeText, Text: huge},
		}},
	}
	limit := 100

	before := llm.MsgsRuneCount(msgs)
	out, res := FitMessages(msgs, limit)
	afterActual := llm.MsgsRuneCount(out)
	t.Logf("res: action=%s before=%d after(报告)=%d limit=%d 实发=%d", res.Action, res.Before, res.After, res.Limit, afterActual)

	if afterActual > limit {
		t.Fatalf("报告已入窗（res.After=%d）但实发 rune 总量=%d 仍超 limit=%d", res.After, afterActual, limit)
	}
	if res.After != afterActual {
		t.Fatalf("res.After=%d 与实发 MsgRuneCount=%d 不同源（幽灵节省未消除）", res.After, afterActual)
	}
	if res.Before != before || before != 10002 {
		t.Fatalf("before 记账异常: %d (want 10002)", res.Before)
	}
	// 部件主导的消息不得被改成比原来更大；且原消息（含部件切片）不被污染。
	if got := llm.MsgRuneCount(msgs[1]); got != 10000 {
		t.Fatalf("调用方原消息被污染：rune=%d", got)
	}
}

func TestL2MixedContentAndPartsConsistentAccounting_Issue308(t *testing.T) {
	msgs := []*schema.Message{
		{Role: schema.User, Content: strings.Repeat("a", 500), UserInputMultiContent: []schema.MessageInputPart{
			{Type: schema.ChatMessagePartTypeText, Text: strings.Repeat("汉", 3000)},
			{Type: schema.ChatMessagePartTypeText, Text: strings.Repeat("字", 3000)},
		}},
		schema.UserMessage("ok"),
	}
	limit := 200
	out, res := FitMessages(msgs, limit)
	afterActual := llm.MsgsRuneCount(out)
	if afterActual > limit {
		t.Fatalf("FitMessages 未真正入窗：实发 %d > limit %d（res.After=%d）", afterActual, limit, res.After)
	}
	if res.After != afterActual {
		t.Fatalf("res.After=%d != 实发 %d", res.After, afterActual)
	}
	if len(msgs[0].UserInputMultiContent) != 2 || utf8.RuneCountInString(msgs[0].UserInputMultiContent[0].Text) != 3000 {
		t.Fatal("不得改写调用方原消息的部件")
	}
}

func TestL3NoProgressOnPartDominatedToolMessage_Issue308(t *testing.T) {
	// L3 候选体量在不可截的多模态部件里：不得产生幽灵节省，也不得死循环。
	msgs := []*schema.Message{
		schema.UserMessage("u"),
		{Role: schema.Tool, Content: strings.Repeat("r", 200), UserInputMultiContent: []schema.MessageInputPart{
			{Type: schema.ChatMessagePartTypeText, Text: strings.Repeat("汉", 3000)},
		}},
	}
	out, res := FitMessages(msgs, 100)
	if res.After != llm.MsgsRuneCount(out) {
		t.Fatalf("res.After=%d != 实发 %d", res.After, llm.MsgsRuneCount(out))
	}
	if res.After < 3000 {
		t.Fatalf("不可截部件不得被记成节省：res.After=%d", res.After)
	}
}
