package wrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// plainChatModel 不支持工具绑定的模型桩（无 WithTools ⇒ 装饰器的 WithTools
// 走「内层模型不支持工具绑定」报错分支）。
type plainChatModel struct{}

func (plainChatModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return &schema.Message{Role: schema.Assistant}, nil
}

func (plainChatModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("plain: stream 未实现")
}

// TestWrapErrorPrefixFamily 错误文案前缀归族（llm#261）：wrap 包内的错误前缀
// 统一为 "wrap: " 家族 + 装饰器名。
//
// 此前同包四种拼写并存（ctxfit / ctxrate / ctxcontinue / wrap），且
// continue.go 的续写打断路径挂着**限速装饰器**的旧前缀（ctxrate）——按前缀
// 排障的日志消费方会把续写故障算到限速装饰器头上。错误标识符是排障归因面，
// 不是修辞。
func TestWrapErrorPrefixFamily(t *testing.T) {
	inner := plainChatModel{} // 非 tool-calling 模型 → WithTools 走报错分支

	// fit：内层模型不支持工具绑定
	_, err := NewFitModel(inner, "s1", "m1", 1000, 0, nil).WithTools(nil)
	assertPrefix(t, err, "wrap: fit ")

	// rate：内层模型不支持工具绑定
	_, err = (&RateModel{BaseChatModel: inner}).WithTools(nil)
	assertPrefix(t, err, "wrap: rate ")

	// continue：内层模型不支持工具绑定
	_, err = NewContinueModel(inner, "s1", nil).WithTools(nil)
	assertPrefix(t, err, "wrap: continue ")

	// continue：续写被 provider 侧打断（此前挂的是限速装饰器旧前缀 ctxrate）
	seq := &seqModel{
		resps: []*schema.Message{seqResp("partial-", "length", 0), seqResp("", "stop", 0)},
		errs:  []error{nil, fmt.Errorf("attempt timeout: %w", context.DeadlineExceeded)},
	}
	cm := NewContinueModel(seq, "R77", nil)
	_, err = cm.Generate(context.Background(), []*schema.Message{bigTool(schema.User, 10)})
	assertPrefix(t, err, "wrap: continue ")
}

// assertPrefix 断言错误文案以指定前缀开头。
func assertPrefix(t *testing.T, err error, prefix string) {
	t.Helper()
	if err == nil {
		t.Fatalf("应有错误返回（前缀 %q）", prefix)
	}
	if !strings.HasPrefix(err.Error(), prefix) {
		t.Fatalf("错误前缀应为 %q，got %q", prefix, err.Error())
	}
}
