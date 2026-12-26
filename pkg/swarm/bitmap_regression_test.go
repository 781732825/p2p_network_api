package swarm

import "testing"

// TestSetBitmapBitGrowsShortSlice 回归测试：旧版对短切片 append 只改局部
// 参数，调用方拿不到扩容后的切片，置位丢失；现在返回扩容后的切片。
func TestSetBitmapBitGrowsShortSlice(t *testing.T) {
	var b []byte
	b = SetBitmapBit(b, 17)
	if len(b) != 3 || !GetBitmapBit(b, 17) {
		t.Fatalf("短切片置位失败: len=%d bit17=%v", len(b), GetBitmapBit(b, 17))
	}
	if got := SetBitmapBit(b, -1); len(got) != 3 {
		t.Fatalf("负索引不应改变切片: len=%d", len(got))
	}
}
