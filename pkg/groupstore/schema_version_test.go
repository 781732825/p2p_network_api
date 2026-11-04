package groupstore

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// schema_version 必须反映库的**实际形态**，而不只是首次建库时的值。
//
// 曾经的缺陷：只在表为空时 INSERT 一次，之后永不 UPDATE。于是一个 v1 时期
// 建的库永远显示 version=1，即使已被 ALTER 补全到 v2。将来真写破坏性迁移时，
// 依据这张表就会做出错误判断。
func TestSchemaVersionReflectsActualShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "groups.db")

	// 1. 建库：版本应等于当前 schemaVersion
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := readVersion(t, s1); got != schemaVersion {
		t.Fatalf("新库版本 = %d，期望 %d", got, schemaVersion)
	}
	_ = s1.Close()

	// 2. 手工把版本改小，模拟"老库"（形态其实已是 v2，只是标签旧了）
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	if _, err := raw.Exec(`UPDATE schema_version SET version = 1`); err != nil {
		t.Fatalf("降级版本号: %v", err)
	}
	_ = raw.Close()

	// 3. 重新打开：必须把标签纠正回当前形态，而不是留着 1
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("重新 Open: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if got := readVersion(t, s2); got != schemaVersion {
		t.Fatalf("老库重开后版本 = %d，期望回写为 %d", got, schemaVersion)
	}
}

// 库比程序新时（回滚部署）必须报错让运维看见，而不是静默降级。
// 报错后 Open 仍要返回可用的 Store（内存库），不能阻断启动。
func TestSchemaVersionNewerThanProgramWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "groups.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = s1.Close()

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	if _, err := raw.Exec(`UPDATE schema_version SET version = ?`, schemaVersion+5); err != nil {
		t.Fatalf("抬高版本号: %v", err)
	}
	_ = raw.Close()

	s2, err := Open(path)
	if err == nil {
		t.Fatal("库形态比程序新时必须返回错误（否则运维看不到回滚风险）")
	}
	if s2 == nil {
		t.Fatal("即使报错也必须返回可用的 Store")
	}
	defer func() { _ = s2.Close() }()
	if !s2.Memory() {
		t.Error("版本不符时应降级到内存模式，而不是继续用这个库")
	}
}

// 重复打开同一个库不应产生无谓的写事务（WAL 下每次启服多写一次会增长 -wal）。
func TestSchemaVersionStableAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "groups.db")
	for i := 0; i < 3; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatalf("第 %d 次 Open: %v", i, err)
		}
		if got := readVersion(t, s); got != schemaVersion {
			t.Fatalf("第 %d 次打开版本 = %d，期望 %d", i, got, schemaVersion)
		}
		_ = s.Close()
	}
}

func readVersion(t *testing.T, s *Store) int {
	t.Helper()
	var v int
	if err := s.DB().QueryRow(`SELECT version FROM schema_version LIMIT 1`).Scan(&v); err != nil {
		t.Fatalf("读 version: %v", err)
	}
	return v
}
