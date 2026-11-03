package api

import "testing"

// 门槛 >255 时必须钳到 255，而不是回绕。
//
// uint8(256) == 0 意味着"完全不校验"——用户设了严格门槛却得到更松的行为，
// 而且没有任何迹象。钳到 255 则是"严格到无人能过"，立刻可见地失败。
func TestClampProtoNoWraparound(t *testing.T) {
	cases := []struct {
		in   uint32
		want uint8
	}{
		{0, 0}, {1, 1}, {254, 254}, {255, 255},
		{256, 255},  // 关键：不能是 0
		{300, 255},  // uint8(300)==44，比设定更松
		{1000, 255}, // uint8(1000)==232
		{1 << 20, 255},
	}
	for _, c := range cases {
		if got := clampProto(c.in); got != c.want {
			t.Errorf("clampProto(%d)=%d want %d", c.in, got, c.want)
		}
	}
}
