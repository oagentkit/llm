package llm

// llm#306 回归：消息列含 nil 元素 + 输入超窗（L2/L3 收敛不了，走到 L4
// fitkit.ToolGroups）时，Client.Generate 不应 panic——应返回带 context too long
// 的可诊断错误（与全链其他判 nil 路径一致）。

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm/llmtest"
)

func TestNilMessageElementInFitL4NoPanic_Issue306(t *testing.T) {
	stub := &llmtest.Model{Script: []llmtest.Resp{{Content: "ok"}}, RepeatLast: true}
	c := NewClient(stub, "stub", nil)
	c.ContextTokens = 1000
	c.MaxOutputTokens = 500

	bigArgs := strings.Repeat("x", 5000)
	msgs := []*schema.Message{
		nil,
		schema.UserMessage(strings.Repeat("u", 20)),
		{Role: schema.Assistant, Content: "", ToolCalls: llmtest.ToolCall("t", bigArgs)},
		{Role: schema.Tool, Content: strings.Repeat("r", 30)},
	}

	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Client.Generate 收到含 nil 元素的消息列时 panic：%v", r)
			}
		}()
		_, err = c.Generate(context.Background(), "R1", msgs)
	}()
	if err == nil {
		t.Fatal("超窗输入应收敛失败返回可诊断错误，而非成功或静默直通")
	}
	if !strings.Contains(err.Error(), "context too long") {
		t.Fatalf("期望 context too long 可诊断错误，实际：%v", err)
	}
	if stub.Calls != 0 {
		t.Fatalf("超窗输入应在本地拦下，模型不应被调用：Calls=%d", stub.Calls)
	}
}
