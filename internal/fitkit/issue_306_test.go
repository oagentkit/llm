package fitkit

// llm#306：ToolGroups 是 fitInput 全链唯一漏判 nil 的一环——消息列含 nil
// 元素时 msgs[i].Role 直接解引用 panic。修复：循环内跳过 nil 元素。

import (
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestToolGroupsSkipsNilElements_Issue306(t *testing.T) {
	msgs := []*schema.Message{
		nil,
		schema.UserMessage("问"),
		nil,
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "f", Arguments: "{}"}}}},
		{Role: schema.Tool, Content: "r1"},
		nil,
		{Role: schema.Tool, Content: "r2"},
		nil,
	}
	var gs [][]int
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("ToolGroups 含 nil 元素时 panic：%v", r)
			}
		}()
		gs = ToolGroups(msgs)
	}()
	if len(gs) != 1 {
		t.Fatalf("组数 = %d, want 1（nil 元素跳过、组的 assistant 后继 Tool 连续）", len(gs))
	}
	// nil 不是 Tool 消息，组内连续性在其处终止：组 = assistant(3) + Tool(4)。
	if len(gs[0]) != 2 || gs[0][0] != 3 || gs[0][1] != 4 {
		t.Fatalf("组成员下标 = %v, want [3 4]", gs[0])
	}
}
