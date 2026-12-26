package wrap

// llm#313 回归：FitMessages 收尾调用 fitkit.CoalesceDropNotes 时，复述历史
// 注记文案的普通 assistant 消息不得被当注记合并删除。

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm"
)

func TestCoalesceSwallowsAssistantMessageQuotingNote_Issue313(t *testing.T) {
	const marker = "microcompact-group"
	note := "[早期工具调用轮已整体丢弃以适配上下文窗口：" + marker + "]"
	// [0] assistant 复述历史注记（小消息，全程不该被动）
	quoter := &schema.Message{Role: schema.Assistant,
		Content: "我注意到上一轮的注记 " + note + "，现在重新调用工具。"}
	msgs := []*schema.Message{quoter}
	// 组 1：assistant 大参数 + 大结果（L1 会清结果、L4 丢整组）
	msgs = append(msgs,
		&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "f", Arguments: strings.Repeat("a", 3000)}}}},
		&schema.Message{Role: schema.Tool, Content: strings.Repeat("b", 3000)})
	// 组 2..6（保留最近 5 组）：assistant 大参数 + 受保护结果（L4 整组跳过）
	for i := 0; i < 5; i++ {
		msgs = append(msgs,
			&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "c", Function: schema.FunctionCall{Name: "f", Arguments: strings.Repeat("p", 900)}}}},
			&schema.Message{Role: schema.Tool, Content: "<system-reminder>keep</system-reminder>"})
	}
	out, res := FitMessages(msgs, 4000)
	t.Logf("action=%s cleared=%d dropped=%d before=%d after=%d 实发=%d",
		res.Action, res.Cleared, res.Dropped, res.Before, res.After, llm.MsgsRuneCount(out))
	kept := false
	for _, m := range out {
		if m != nil && m.Role == schema.Assistant && strings.Contains(m.Content, "重新调用工具") && strings.Contains(m.Content, marker) {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("复述注记的 assistant 消息被 CoalesceDropNotes 当成注记合并删除（输出里已无原文）：action=%s", res.Action)
	}
}
