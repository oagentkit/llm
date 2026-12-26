package llm

// llm#309 回归：裸模型流式收尾记账的估算分支漏计 ToolCalls/MultiContent——
// forwardStream 合成出账消息只搬 Content，绕过 estimateMsgTokens 单源。
// 流式 + 端点无 usage + 工具调用 ⇒ completion 估算只剩正文，预算闸失效方向。

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm/llmtest"
)

func TestStreamAccountingEstimateIncludesToolCalls_Issue309(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{
		Content:   "he",
		ToolCalls: llmtest.ToolCall("bigtool", strings.Repeat("x", 5000)),
	}}}
	budget := NewBudget(1_000_000)
	c := NewClient(m, "stub", budget)
	rec := make(chan UsageRecord, 1)
	c.OnUsageDetailed = func(stage string, r UsageRecord) { rec <- r }

	sr, err := c.RawModel().Stream(context.Background(), []*schema.Message{schema.UserMessage(strings.Repeat("u", 30))})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for {
		if _, err := sr.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", err)
		}
	}
	sr.Close()

	r := <-rec
	if r.CompletionTokens < 1500 {
		t.Fatalf("流式收尾记账的 completion 估算=%d，期望 ≥1500（工具名+5000 字符参数 JSON）", r.CompletionTokens)
	}
	if budget.Used() < 1500 {
		t.Fatalf("预算扣减=%d，期望 ≥1500——工具调用参数在裸模型流式路径上漏计", budget.Used())
	}
}

// splitToolStreamModel 参数分片流式桩：两帧同一 Index 的工具调用（首帧给
// 名称/ID，次帧只给参数增量），无 usage。
type splitToolStreamModel struct{}

func (s *splitToolStreamModel) Generate(context.Context, []*schema.Message, ...einomodel.Option) (*schema.Message, error) {
	return nil, errors.New("not used")
}

func (s *splitToolStreamModel) Stream(context.Context, []*schema.Message, ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	idx := 0
	sr, sw := schema.Pipe[*schema.Message](3)
	if closed := sw.Send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{
		Index: &idx, ID: "call_1", Type: "function",
		Function: schema.FunctionCall{Name: "bigtool"},
	}}}, nil); closed {
		return nil, errors.New("stream writer closed")
	}
	if closed := sw.Send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{
		Index:    &idx,
		Function: schema.FunctionCall{Arguments: strings.Repeat("x", 5000)},
	}}}, nil); closed {
		return nil, errors.New("stream writer closed")
	}
	sw.Close()
	return sr, nil
}

func TestStreamAccountingMergesToolCallFragments_Issue309(t *testing.T) {
	budget := NewBudget(1_000_000)
	c := NewClient(&splitToolStreamModel{}, "stub", budget)
	rec := make(chan UsageRecord, 1)
	c.OnUsageDetailed = func(stage string, r UsageRecord) { rec <- r }

	sr, err := c.RawModel().Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for {
		if _, err := sr.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", err)
		}
	}
	sr.Close()

	r := <-rec
	if r.CompletionTokens < 1500 {
		t.Fatalf("参数分片流的 completion 估算=%d，期望 ≥1500（按 Index 合并后计工具名+参数）", r.CompletionTokens)
	}
}

// multiContentStreamModel 多模态文本部件流式桩：单帧 UserInputMultiContent
// 文本部件（Content 为空、无 usage）。
type multiContentStreamModel struct{}

func (s *multiContentStreamModel) Generate(context.Context, []*schema.Message, ...einomodel.Option) (*schema.Message, error) {
	return nil, errors.New("not used")
}

func (s *multiContentStreamModel) Stream(context.Context, []*schema.Message, ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](2)
	if closed := sw.Send(&schema.Message{Role: schema.Assistant, UserInputMultiContent: []schema.MessageInputPart{{
		Type: schema.ChatMessagePartTypeText, Text: strings.Repeat("汉", 3000),
	}}}, nil); closed {
		return nil, errors.New("stream writer closed")
	}
	sw.Close()
	return sr, nil
}

func TestStreamAccountingEstimateIncludesMultiContent_Issue309(t *testing.T) {
	budget := NewBudget(1_000_000)
	c := NewClient(&multiContentStreamModel{}, "stub", budget)
	rec := make(chan UsageRecord, 1)
	c.OnUsageDetailed = func(stage string, r UsageRecord) { rec <- r }

	sr, err := c.RawModel().Stream(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for {
		if _, err := sr.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("Recv: %v", err)
		}
	}
	sr.Close()

	r := <-rec
	if r.CompletionTokens < 1500 {
		t.Fatalf("多模态文本部件流的 completion 估算=%d，期望 ≥1500（3000 个汉字部件）", r.CompletionTokens)
	}
}
