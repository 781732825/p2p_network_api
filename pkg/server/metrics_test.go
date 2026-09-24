package server

import "testing"

// TestSampleRespectsMetricsEnabled 采样开关：关闭时既不记录 legacy 指标也不记录 P2P 统计样本。
func TestSampleRespectsMetricsEnabled(t *testing.T) {
	on := newOpsTestServer(defaultConfig())
	on.sample()
	if n := len(on.metrics.all()); n != 1 {
		t.Fatalf("开启采样应记录 1 条指标，实际 %d", n)
	}
	if n := len(on.lifetime.samplesSnapshot()); n != 1 {
		t.Fatalf("开启采样应记录 1 条 P2P 样本，实际 %d", n)
	}

	fc := defaultConfig()
	fc.MetricsEnabled = false
	off := newOpsTestServer(fc)
	off.sample()
	if n := len(off.metrics.all()); n != 0 {
		t.Fatalf("关闭采样不得记录指标，实际 %d", n)
	}
	if n := len(off.lifetime.samplesSnapshot()); n != 0 {
		t.Fatalf("关闭采样不得记录 P2P 样本，实际 %d", n)
	}
}

// TestRingsRespectSetMax 指标/样本环形容量动态调整：裁掉旧条、保留最新 max 条。
func TestRingsRespectSetMax(t *testing.T) {
	m := newMetricsLog(1440)
	for i := 0; i < 5; i++ {
		m.add(MetricSample{Online: i})
	}
	m.SetMax(2)
	all := m.all()
	if len(all) != 2 {
		t.Fatalf("metrics SetMax 后应剩 2 条，实际 %d", len(all))
	}
	if all[0].Online != 3 || all[1].Online != 4 {
		t.Fatalf("应保留最新 2 条，实际 online=%d,%d", all[0].Online, all[1].Online)
	}

	lt := newLifetimeStats()
	for i := 0; i < 5; i++ {
		lt.addSample(P2PRuntimeSample{UDPAttempts: uint64(i)})
	}
	lt.SetMax(2)
	snap := lt.samplesSnapshot()
	if len(snap) != 2 {
		t.Fatalf("lifetime SetMax 后应剩 2 条，实际 %d", len(snap))
	}
	if snap[0].UDPAttempts != 3 || snap[1].UDPAttempts != 4 {
		t.Fatalf("应保留最新 2 条，实际 attempts=%d,%d", snap[0].UDPAttempts, snap[1].UDPAttempts)
	}
}

// TestDefaultConfigOpsDefaults 运维字段默认值：采样每分钟一条保留 1440 条、定时清理默认关。
func TestDefaultConfigOpsDefaults(t *testing.T) {
	fc := defaultConfig()
	if !fc.MetricsEnabled {
		t.Fatal("指标采样默认应开启")
	}
	if fc.MetricsInterval != 1 {
		t.Fatalf("采样间隔默认应为 1 分钟，实际 %d", fc.MetricsInterval)
	}
	if fc.MetricsMax != 1440 {
		t.Fatalf("指标保留条数默认应为 1440，实际 %d", fc.MetricsMax)
	}
	if fc.MemoryCleanupEnabled {
		t.Fatal("定时清理默认应关闭")
	}
	if fc.MemoryCleanupHours != 24 {
		t.Fatalf("清理间隔默认应为 24 小时，实际 %d", fc.MemoryCleanupHours)
	}
}
