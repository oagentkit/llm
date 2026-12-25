package llm

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/oagentkit/llm/llmtest"
	"github.com/oagentkit/llm/port"
)

// 预算耗尽：**错误形态与失败分类单源**。
//
// 背景：llm#294 给 Client 路径补了调用前预算闸，并引入哨兵 port.ErrBudgetExhausted。
// 但哨兵只接进了 Client 一条路径——Resilient 降级链（walkChain/stepChain）与
// 裸模型计量层（rawmodel.go，ADK/ReAct 走的正是这条）仍返回裸 fmt.Errorf：
// 宿主 errors.Is(err, port.ErrBudgetExhausted) 在这两条路径上判不出来 ⇒
// 「预算耗尽」被当成普通失败（可重试/换模型），闸门只拦住了那一轮 provider
// 调用，结论却传不出去。
//
// 三条判据：
//   ① 三道闸产出同一种错误：哨兵可判 + 文案同一形态；
//   ② Resilient 环内复查（逐 provider）同样产出哨兵，且下一环不被调用；
//   ③ ClassifyLLMError 把预算耗尽判成**不可重试**（预算不会自己 refill）。

// budgetExhaustedShape 预算耗尽错误的唯一文案形态（stage 与用量可变）。
var budgetExhaustedShape = regexp.MustCompile(`^llm: \S+ 任务 token 预算已耗尽（\d+）$`)

// exhaustedBudget 造一个已耗尽的预算（limit 100、已用 100）。
func exhaustedBudget() *Budget {
	b := NewBudget(100)
	b.Add(100)
	return b
}

// TestBudgetExhaustedSameShapeAcrossGates 三道闸产出同一种错误：宿主只认一份
// 契约（哨兵可判 + 文案可比），不必逐路径记「这条路径的错误长什么样」。
func TestBudgetExhaustedSameShapeAcrossGates(t *testing.T) {
	// ① Client 路径（llm#294 已接哨兵）。
	m1 := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "ok"}}}
	c1 := NewClient(m1, "test", exhaustedBudget())
	_, clientErr := c1.Generate(context.Background(), "R1", msgs("hi"))

	// ② Resilient 降级链入口闸。
	p := newFakeProvider("primary", llmtest.Resp{Content: "ok"})
	r, err := NewResilient(NewFallbackChain(p), ResilientConfig{})
	if err != nil {
		t.Fatal(err)
	}
	r.Budget = exhaustedBudget()
	_, resilientErr := r.Generate(context.Background(), "R1", msgs("hi"))

	// ③ 裸模型计量层（ADK/ReAct 路径）。
	m3 := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "ok"}}}
	c3 := NewClient(m3, "test", exhaustedBudget())
	_, rawErr := c3.RawModel().Generate(context.Background(), msgs("hi"))

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"Client.Generate", clientErr},
		{"Resilient.Generate", resilientErr},
		{"RawModel.Generate", rawErr},
	} {
		if tc.err == nil {
			t.Fatalf("%s: 预算耗尽应报错", tc.name)
		}
		if !errors.Is(tc.err, port.ErrBudgetExhausted) {
			t.Fatalf("%s: 预算耗尽必须可 errors.Is(err, port.ErrBudgetExhausted) 判（宿主据此分流）：%v", tc.name, tc.err)
		}
		if !budgetExhaustedShape.MatchString(tc.err.Error()) {
			t.Fatalf("%s: 文案应与其它闸同形态 %s：%v", tc.name, budgetExhaustedShape, tc.err)
		}
	}
}

// TestResilientPerProviderBudgetGateSentinel 环内复查（逐 provider）同样产出
// 哨兵，且下一环的模型不被调用——否则「预算耗尽」退化成一次普通失败，
// 降级链会带着已烧穿的预算继续往下走。
func TestResilientPerProviderBudgetGateSentinel(t *testing.T) {
	est := estimateMsgTokens(msgs("hi"))
	if est <= 0 {
		t.Fatalf("测试前提：msgs(\"hi\") 的估算应非零，got %d", est)
	}
	p1 := newFakeProvider("primary", llmtest.Resp{Err: errors.New("boom")})
	p2 := newFakeProvider("fallback", llmtest.Resp{Content: "fallback 不该被调用"})
	r, err := NewResilient(NewFallbackChain(p1, p2), ResilientConfig{RetriesPerModel: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 预算恰好容一次失败面估算：第一环失败记账后见底，第二环入口闸拦下。
	r.Budget = NewBudget(est)

	_, err = r.Generate(context.Background(), "R1", msgs("hi"))
	if !errors.Is(err, port.ErrBudgetExhausted) {
		t.Fatalf("环内复查应产出预算哨兵：%v", err)
	}
	if calls := p2.ModelValue.(*llmtest.Model).Calls; calls != 0 {
		t.Fatalf("预算耗尽后下一环不得发起调用：Calls = %d", calls)
	}
}

// TestClassifyBudgetExhaustedNotRetryable 预算耗尽是**永久性**失败：预算不会
// 自己 refill，重试只会让宿主在同一条死路上再耗一轮。此前它落到
// ClassifyLLMError 的 default 分支（Retryable:true）——更糟的是判定还取决于
// 错误文案里的用量数字：used=429 会被当成限速（可重试）、used=401 会被当成
// 鉴权失败（不可重试），同一判定随数字翻转。
func TestClassifyBudgetExhaustedNotRetryable(t *testing.T) {
	m := &llmtest.Model{RepeatLast: true, Script: []llmtest.Resp{{Content: "ok"}}}
	c := NewClient(m, "test", exhaustedBudget())
	_, err := c.Generate(context.Background(), "R1", msgs("hi"))
	if err == nil {
		t.Fatal("预算耗尽应报错")
	}
	if ClassifyLLMError(err).Retryable {
		t.Fatalf("预算耗尽不可重试（预算不会自己 refill）：%v", err)
	}
	if RetryableLLMError(err) {
		t.Fatalf("RetryableLLMError 应判不可重试：%v", err)
	}
}
