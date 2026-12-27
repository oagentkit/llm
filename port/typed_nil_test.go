package port

import (
	"context"
	"errors"
	"testing"
)

// WithCompleter 收到 typed-nil Completer 时与未提供同口径：不挂空环节，
// 链空返回 ErrEmptyChain / 只走有效环节，不得在 nil 接收者 Complete 上 panic。
func TestChainTypedNilCompleter(t *testing.T) {
	var nilC *fakeCompleter
	ch := NewChain(WithCompleter("nil", nilC))
	if _, err := ch.Complete(context.Background(), Request{Prompt: "hi"}); !errors.Is(err, ErrEmptyChain) {
		t.Fatalf("仅挂 typed-nil 环节应返回 ErrEmptyChain，实得 %v", err)
	}
	ok := &fakeCompleter{name: "ok", out: "fine"}
	ch = NewChain(WithCompleter("nil", nilC), WithCompleter("ok", ok))
	got, err := ch.Complete(context.Background(), Request{Prompt: "hi"})
	if err != nil || got != "fine" {
		t.Fatalf("typed-nil 环节应被跳过、走到有效环节：got=%q err=%v", got, err)
	}
}

// WithBudget 收到 typed-nil TokenAccountant 时与 nil 同口径（闸常开），
// 不得在 Remaining 上 nil 解引用 panic。
func TestChainTypedNilBudget(t *testing.T) {
	var nilB *Budget
	ch := NewChain(
		WithCompleter("ok", &fakeCompleter{name: "ok", out: "fine"}),
		WithBudget(nilB),
	)
	got, err := ch.Complete(context.Background(), Request{Prompt: "hi"})
	if err != nil || got != "fine" {
		t.Fatalf("typed-nil 预算应等价未绑定：got=%q err=%v", got, err)
	}
}
