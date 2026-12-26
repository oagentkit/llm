package llm

// llm#310 / #312 回归：nil 防御只查接口 nil——typed-nil（接口非 nil、动态
// 指针 nil）绕过构造/注册期拦截，首次调用在 nil 接收者上 panic。
// 修复：家族统一 isNilValue 判据（typed-nil 感知）。

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/oagentkit/llm/llmtest"
)

func TestWithRateLimitRetryTypedNilModel_Issue310(t *testing.T) {
	var typedNil *llmtest.Model // 接口值非 nil，动态指针 nil
	m := WithRateLimitRetry(typedNil)
	if m != nil {
		got := func() (panicked any) {
			defer func() { panicked = recover() }()
			_, _ = m.Generate(context.Background(), []*schema.Message{schema.UserMessage(strings.Repeat("u", 4))})
			return nil
		}()
		if got != nil {
			t.Fatalf("WithRateLimitRetry 包装 typed-nil 模型后首次 Generate panic：%v", got)
		}
		t.Fatal("typed-nil 应按 nil 档原样返回 nil（与接口 nil 同款），不得包装成调用期 panic 的装饰器")
	}
}

func TestStageRouterRejectsTypedNilGenerator_Issue312(t *testing.T) {
	defOK := NewClient(&llmtest.Model{Script: []llmtest.Resp{{Content: "ok"}}, RepeatLast: true}, "def", nil)

	// Use：typed-nil Generator 必须注册期 panic（与 Use(nil) 同款）。
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("Use 注册 typed-nil Generator 应注册期 panic（typed-nil 感知）")
			}
		}()
		var typedNil *Client
		NewStageRouter(defOK).Use("R1", typedNil)
	}()

	// NewStageRouter：typed-nil def 同样注册期 panic。
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("NewStageRouter typed-nil def 应构造期 panic")
			}
		}()
		var typedNil *Client
		NewStageRouter(typedNil)
	}()

	// 正常装配不受影响。
	sr := NewStageRouter(defOK)
	sr.Use("R1", defOK)
	if _, err := sr.Generate(context.Background(), "R1", []*schema.Message{schema.UserMessage("hi")}); err != nil {
		t.Fatalf("正常装配生成失败：%v", err)
	}
}
