package server

import (
	"fmt"
	"testing"
)

// 回归：事件环此前满后每条事件整体 memmove（O(n) 且持锁）。
// 头索引环化后 addEvent 恒 O(1)，环形覆盖/动态 SetMax/latest 语义不变。
func TestEventLogRingWraparound(t *testing.T) {
	el := newLifetimeEventLog(4, "run", nil)
	for i := 0; i < 10; i++ {
		el.addEvent(Event{Kind: "k", Text: fmt.Sprint(i)})
	}
	if got := el.count(); got != 4 {
		t.Fatalf("count=%d, want 4", got)
	}
	latest := el.latest(4)
	for i, want := range []string{"9", "8", "7", "6"} { // 最新在前
		if latest[i].Text != want {
			t.Fatalf("latest[%d]=%s, want %s", i, latest[i].Text, want)
		}
	}
	if latest[0].EventID == latest[1].EventID {
		t.Fatal("event IDs must be unique")
	}
	// latest(n>count) 不越界
	if got := el.latest(100); len(got) != 4 {
		t.Fatalf("latest(100)=%d entries, want 4", len(got))
	}
}

// SetMax 收缩/扩张/转不限制：始终保留最新条目且顺序正确。
func TestEventLogSetMaxTransitions(t *testing.T) {
	el := newLifetimeEventLog(0, "run", nil) // 先不限制
	for i := 0; i < 8; i++ {
		el.addEvent(Event{Kind: "k", Text: fmt.Sprint(i)})
	}
	el.SetMax(3) // 收缩：保留最新 3 条
	if got := el.count(); got != 3 {
		t.Fatalf("after shrink count=%d, want 3", got)
	}
	if latest := el.latest(3); latest[0].Text != "7" || latest[2].Text != "5" {
		t.Fatalf("after shrink order wrong: %s,%s,%s", latest[0].Text, latest[1].Text, latest[2].Text)
	}
	for i := 8; i < 12; i++ { // 继续写入触发环形覆盖
		el.addEvent(Event{Kind: "k", Text: fmt.Sprint(i)})
	}
	if latest := el.latest(3); latest[0].Text != "11" || latest[2].Text != "9" {
		t.Fatalf("after wrap order wrong: %s,%s,%s", latest[0].Text, latest[1].Text, latest[2].Text)
	}
	el.SetMax(6) // 扩张：容量变大，现有 3 条不丢（容量≠条数）
	if got := el.count(); got != 3 {
		t.Fatalf("after grow count=%d, want 3", got)
	}
	if latest := el.latest(3); latest[0].Text != "11" || latest[2].Text != "9" {
		t.Fatalf("after grow order wrong: %s,%s,%s", latest[0].Text, latest[1].Text, latest[2].Text)
	}
	el.SetMax(0) // 转不限制：退化为追加
	for i := 12; i < 15; i++ {
		el.addEvent(Event{Kind: "k", Text: fmt.Sprint(i)})
	}
	if got := el.count(); got != 6 {
		t.Fatalf("after unlimited count=%d, want 6", got)
	}
	if latest := el.latest(1); latest[0].Text != "14" {
		t.Fatalf("newest=%s, want 14", latest[0].Text)
	}
}
