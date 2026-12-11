package llm

import (
	"context"
	"testing"
	"time"

	"github.com/oekit/pkg/mathx"
)

// TestWaitBackoffGapCancelReturnsImmediately 退避等待的取消路径（llm#260）：
// ctx 先取消时必须**立刻**返回 ctx.Err()，不等满退避窗口。
//
// 口径说明：计时器是否「即刻释放」本身不可从外部观测（time.After 与
// time.NewTimer+Stop 的差别在运行期不可见），可观测的是「取消路径不等满」
// ——本用例把退避窗口设到 5 分钟，取消后要求亚秒级返回。
func TestWaitBackoffGapCancelReturnsImmediately(t *testing.T) {
	cases := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{
			name: "已取消",
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
			wantErr: context.Canceled,
		},
		{
			name: "超时",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 20*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			start := time.Now()
			// attempt=1 → 退避窗口 = base = 5 分钟（取消路径不该等它）
			err := waitBackoffGap(ctx, 1, 5*time.Minute, 10*time.Minute, false, mathx.NewUnstable(0))
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("取消路径必须返回错误")
			}
			if err.Error() != tc.wantErr.Error() {
				t.Fatalf("错误应为 %v，got %v", tc.wantErr, err)
			}
			if elapsed > time.Second {
				t.Fatalf("取消路径必须立刻返回，实际耗时 %v", elapsed)
			}
		})
	}
}

// TestWaitBackoffGapWaitsFullDelay 正常路径的等待时长逐字不变（llm#260）：
// 退避窗口未被取消打断时，等待满窗口后返回 nil。
func TestWaitBackoffGapWaitsFullDelay(t *testing.T) {
	const delay = 40 * time.Millisecond
	start := time.Now()
	if err := waitBackoffGap(context.Background(), 1, delay, time.Second, false, mathx.NewUnstable(0)); err != nil {
		t.Fatalf("正常路径不该返回错误: %v", err)
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Fatalf("正常路径应等待满窗口 %v，实际 %v", delay, elapsed)
	}
}
