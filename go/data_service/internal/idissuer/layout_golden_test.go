package idissuer

import (
	"context"
	"testing"
)

// 金样:计数器位布局与纪元的字面值。本包其余单测都用 regionShift、seqBits、epochUnix 这些符号拼期望值,
// 常量被改时期望值跟着变、照样通过;这里写死数字,改了任何一项都会失败。
// 开始发正式号之后这几项都不能改(包注释「计数器结构」;docs/design/launch-irreversible-parameters.md §2):
//   - 改位宽或移位:各地域靠最高 6 位互不相交,位宽一变,新号可能落进别的地域或本地域已经发过的区间。
//   - 把纪元调晚:同一时刻算出的时间下限变小,登记处丢码时凭时间重算的上界(reRegisterHighWater)可能盖不住已发的号。
func TestCounterLayoutGolden(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want uint64
	}{
		{"regionBits", regionBits, 6},
		{"timeBits", timeBits, 33},
		{"seqBits", seqBits, 24},
		{"regionShift", regionShift, 57},
		{"MaxRegion", uint64(MaxRegion), 63},
		{"epochUnix", uint64(epochUnix), 1767225600}, // 2026-01-01 00:00:00 UTC
	} {
		if c.got != c.want {
			t.Fatalf("%s=%d, want %d", c.name, c.got, c.want)
		}
	}

	// 走一遍真实发号路径:地域 1、纪元后 26,000,000 秒(testNow),空记录上发出的第一个号就是时间下限
	// 1<<57 | 26000000<<24 = 144551395691855872。数字由独立脚本算出,不引用上面的常量。
	h := newHarness(t)
	lo, _, err := h.production(1).Allocate(context.Background(), "player", 100)
	if err != nil {
		t.Fatal(err)
	}
	if lo != 144551395691855872 {
		t.Fatalf("lo=%d, want 144551395691855872", lo)
	}
}
