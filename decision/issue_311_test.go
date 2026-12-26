package decision

// llm#311 回归：APIError.Error() 的 300 字节截断按字节切，中文响应体被切进
// 多字节 rune 中间、错误文案尾部非法 UTF-8。修复：保持 300 字节上限但按
// rune 边界回退。

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAPIErrorTruncationKeepsValidUTF8_Issue311(t *testing.T) {
	body := `{"error":"` + strings.Repeat("汉", 145) + `"}`
	e := &APIError{Status: 500, Body: body}
	msg := e.Error()
	if !utf8.ValidString(msg) {
		t.Fatalf("APIError.Error() 产出非法 UTF-8 文案（字节截断切进多字节 rune 中间）：%q", msg)
	}
	if !strings.Contains(msg, "…") {
		t.Fatalf("超长响应体应截断并带省略号：%q", msg)
	}

	// 超长 Message 同样按 rune 边界截断且 UTF-8 合法。
	e2 := &APIError{Status: 502, Message: strings.Repeat("错", 400)}
	if msg2 := e2.Error(); !utf8.ValidString(msg2) {
		t.Fatalf("APIError.Error()（Message 路径）产出非法 UTF-8：%q", msg2)
	}

	// 短文案不截断。
	e3 := &APIError{Status: 500, Body: "short"}
	if got := e3.Error(); got != "decision: 端点返回 HTTP 500: short" {
		t.Fatalf("短文案不应变化：%q", got)
	}
}
