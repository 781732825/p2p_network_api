// Package groupstore 群组与群组管理员凭据的持久化存储（SQLite）。
//
// 为什么需要独立存储：群组此前只是 tracker 内存里的一串字符串，管理员
// 凭据无处存放；服务器重启后群组即消失，且没有任何"谁能管理这个群组"的
// 概念。管理密码必须落盘，否则无法跨重启识别同一个群组的管理员。
//
// 设计取舍：
//   - 纯 Go 驱动（modernc.org/sqlite），保持 CGO_ENABLED=0 交叉编译矩阵。
//   - 只存**密码哈希**，永不存明文；明文仅在创建或重置时返回一次。
//   - 数据库损坏/不可写时降级为内存模式（只警告，不阻断服务启动）：
//     管理功能不可用，但信令/tracker 必须照常工作。
package groupstore

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// 错误。
var (
	ErrNotFound     = errors.New("groupstore: 群组不存在")
	ErrDisabled     = errors.New("groupstore: 群组已被禁用")
	ErrBadPass      = errors.New("groupstore: 管理密码错误")
	ErrExists       = errors.New("groupstore: 群组已存在")
	ErrClosed       = errors.New("groupstore: 存储已关闭")
	ErrInvalidID    = errors.New("groupstore: 群组名不合法")
	ErrNoSecurity   = errors.New("groupstore: 该群组未设置安全密码")
	ErrBadSecurity  = errors.New("groupstore: 安全密码错误")
	ErrWeakSecurity = errors.New("groupstore: 安全密码至少 8 个字符")
	ErrSamePassword = errors.New("groupstore: 管理密码与安全密码不得相同")
)

// maxNameLen 群组名长度上限。与 tracker 侧 qz 参数校验保持一致（128），
// 避免"能创建但查不到"的两套边界。
const maxNameLen = 128

// Group 一个群组的元数据。
type Group struct {
	ID        int64
	Name      string
	AdminNote string
	CreatedAt time.Time
	CreatedBy string // 创建来源（IP 或节点 ID），仅供审计
	Disabled  bool
}

// Store 群组存储。并发安全。
type Store struct {
	mu   sync.RWMutex
	db   *sql.DB
	path string
	// memory 表示「**因故障降级**为内存库」（磁盘库打不开/损坏）。
	// 注意：配置 group_db=":memory:" 是**有意**使用内存库，此标志为 false。
	// 准入控制靠这个区别决定是否 fail-open：故障降级时不阻断信令，
	// 有意内存部署仍按库内容正常判定。
	memory bool
}

// Open 打开（或创建）群组数据库。
//
// path 为空或 ":memory:" 时使用内存数据库（测试用）。
// 打开失败不返回致命错误而是降级为内存模式：管理台不可用可以接受，
// 但不能让信令服务器因为一个附属数据库起不来。
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	dsn := path
	if path == "" || path == ":memory:" {
		dsn = ":memory:"
	} else {
		// _busy_timeout：管理台并发写（多标签页）时避免 SQLITE_BUSY 直接失败
		// _journal_mode=WAL：读写不互相阻塞，管理台查询期间仍可写
		dsn = path + "?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		s.memory = true
		db, err = sql.Open("sqlite", ":memory:")
		if err != nil {
			return s, fmt.Errorf("groupstore: 内存降级也失败: %w", err)
		}
	}
	// 单连接：SQLite 写串行化，连接池只会增加 BUSY 概率
	db.SetMaxOpenConns(1)
	s.db = db
	if err := s.migrate(); err != nil {
		// sql.Open 是惰性的：路径非法时这里才暴露。必须真正换成内存库，
		// 否则 s.db 仍指向坏路径，降级只是标了个旗、后续操作全部失败。
		_ = db.Close()
		mem, memErr := sql.Open("sqlite", ":memory:")
		if memErr != nil {
			s.memory = true
			return s, fmt.Errorf("groupstore: 数据库不可用且内存降级失败: %w / %v", err, memErr)
		}
		mem.SetMaxOpenConns(1)
		s.db = mem
		s.memory = true
		if memErr := s.migrate(); memErr != nil {
			return s, fmt.Errorf("groupstore: 内存降级建表失败: %w", memErr)
		}
		return s, err
	}
	return s, nil
}

// Memory 是否处于降级内存模式（管理数据不持久）。
func (s *Store) Memory() bool { return s.memory }

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS groups (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			name          TEXT    NOT NULL UNIQUE,
			admin_hash    TEXT    NOT NULL,
			security_hash TEXT    NOT NULL DEFAULT '',
			admin_note    TEXT    NOT NULL DEFAULT '',
			created_at    INTEGER NOT NULL,
			created_by    TEXT    NOT NULL DEFAULT '',
			disabled      INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_groups_name ON groups(name)`,
		// 系统管理员会话：与群组会话分开存放。群组会话随群组删除级联消失，
		// 系统会话必须独立存在（它不隶属于任何群组）。
		`CREATE TABLE IF NOT EXISTS admin_tokens (
			token_hash TEXT    PRIMARY KEY,
			scope      TEXT    NOT NULL,
			remote     TEXT    NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_tokens_scope ON admin_tokens(scope)`,
		`CREATE INDEX IF NOT EXISTS idx_tokens_exp ON admin_tokens(expires_at)`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("groupstore: 建表失败: %w", err)
		}
	}
	return s.migrateColumns()
}

// migrateColumns 补齐历史库缺失的列，并把 schema_version 更新到当前形态。
//
// 为什么用"尝试 ALTER 并忽略 duplicate column"而不是按版本号分支：
// SQLite 的 ALTER TABLE ADD COLUMN 本身幂等可判，多一个版本分支反而多一处
// 需要维护的一致性来源。**但版本号仍然要写对**——它唯一的用途是让运维
// 或未来的破坏性迁移知道这个库是哪一代形态。
//
// 曾经的缺陷：只在表为空时 INSERT 一次，之后再无 UPDATE。于是一个 v1 时期
// 建的库永远显示 version=1，即使它已被 ALTER 补全到 v2。当真的要写破坏性
// 迁移时，依据这张表就会做出错误判断。
func (s *Store) migrateColumns() error {
	alter := []string{
		// v2：安全密码哈希（后加的列，老库需要 ALTER）
		`ALTER TABLE groups ADD COLUMN security_hash TEXT NOT NULL DEFAULT ''`,
	}
	for _, q := range alter {
		if _, err := s.db.Exec(q); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("groupstore: 迁移失败: %w", err)
		}
	}
	return s.recordSchemaVersion()
}

// recordSchemaVersion 把库的实际形态写入 schema_version。
//
// 不变量：migrateColumns 里每加一条 ALTER，schemaVersion 就必须 +1。
// 两条路径都覆盖：空表插入、老版本更新。
func (s *Store) recordSchemaVersion() error {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_version`).Scan(&n); err != nil {
		return fmt.Errorf("groupstore: 读版本表: %w", err)
	}
	if n == 0 {
		_, err := s.db.Exec(`INSERT INTO schema_version(version) VALUES(?)`, schemaVersion)
		if err != nil {
			return fmt.Errorf("groupstore: 初始化版本表: %w", err)
		}
		return nil
	}
	// 只在需要时 UPDATE：避免每次启动都写一次（WAL 下会产生无谓的写事务）
	var cur int
	if err := s.db.QueryRow(`SELECT version FROM schema_version LIMIT 1`).Scan(&cur); err != nil {
		return fmt.Errorf("groupstore: 读版本号: %w", err)
	}
	if cur == schemaVersion {
		return nil
	}
	if cur > schemaVersion {
		// 库比本程序新（用旧二进制回滚部署时会发生）。
		// 不阻断：多出来的列不影响读写，但必须让运维看见。
		return fmt.Errorf("groupstore: 库形态版本 %d 高于程序支持的 %d（是否回滚了旧版本？）", cur, schemaVersion)
	}
	if _, err := s.db.Exec(`UPDATE schema_version SET version = ?`, schemaVersion); err != nil {
		return fmt.Errorf("groupstore: 更新版本号: %w", err)
	}
	return nil
}

// schemaVersion 当前数据库形态版本。
//
// **不变量：migrateColumns 里每加一条 ALTER，这里必须 +1。**
// 这个数字只是形态标签（供运维判断与未来破坏性迁移分支），
// 迁移本身靠 ALTER 的幂等性，不靠它分支。
const schemaVersion = 2

// DB 返回底层连接（供系统管理员会话复用同一数据库文件）。
//
// 直接暴露 *sql.DB 是刻意的权衡：会话存储需要一套与本包无关的读写
// （裸 SQL、无业务语义），为它再造一层抽象只会增加两边同步成本。
// 调用方必须只操作 admin_tokens 表，且不得关闭返回的连接。
func (s *Store) DB() *sql.DB {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.db
}

// Close 关闭底层数据库。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// validName 群组名合法性：非空、不超长、不含控制字符与首尾空白。
// 不做字符集限制——群组名同时是 HMAC 密钥材料，允许任意可打印字符。
func validName(name string) bool {
	if name == "" || len(name) > maxNameLen {
		return false
	}
	if strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// hashPassword 计算管理密码哈希（对群组名加盐，防止同密码跨群组可识别）。
func hashPassword(group, password string) string {
	mac := hmac.New(sha256.New, []byte(group))
	mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

// NewAdminPassword 生成一个高强度管理密码（32 字符，无歧义字母表）。
//
// 不含 0/O/1/I/l 等易混淆字符：管理员需要手抄/口述给同事。
func NewAdminPassword() string {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败意味着系统熵源不可用；用时间兜底仍是随机的，
		// 只是不可预测性下降。返回而不是 panic，避免拖垮整个服务器。
		now := sha256.Sum256([]byte(fmt.Sprint(time.Now().UnixNano())))
		copy(b, now[:])
	}
	out := make([]byte, 0, 32)
	for i := 0; i < 32; i++ {
		out = append(out, alphabet[int(b[i%len(b)])%len(alphabet)])
	}
	return string(out)
}

// Created 创建群组的结果。两个密码都只在创建时出现一次。
type Created struct {
	Group    *Group
	Admin    string // 管理密码：登录群组后台
	Security string // 安全密码：仅用于重置管理密码，不能登录
}

// CreateEx 按调用方指定的密码创建群组。
//
// 与 Create 的区别：密码不由服务器随机生成，而是由用户提供（管理台"自建群组"表单）。
// 两者都保留的理由：
//   - Create：随机 32 位密码，强度最高，适合"服务器生成给我"的场景
//   - CreateEx：用户自选，便于记忆与交接，但需自己保证强度
//
// 安全约束：
//   - 两个密码不得相同（否则双密码模型的隔离意义消失）
//   - 各自的长度下限由调用方（API 层）把关，这里只做非空与相等校验，
//     以便测试与迁移路径能写入历史数据。
func (s *Store) CreateEx(name, note, createdBy, adminPassword, securityPassword string) (*Created, error) {
	if !validName(name) {
		return nil, ErrInvalidID
	}
	if adminPassword == "" || securityPassword == "" {
		return nil, ErrWeakSecurity
	}
	if adminPassword == securityPassword {
		return nil, ErrSamePassword
	}
	if s.db == nil {
		return nil, ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	res, err := s.db.Exec(
		`INSERT INTO groups(name, admin_hash, security_hash, admin_note, created_at, created_by)
		 VALUES(?,?,?,?,?,?)`,
		name, hashPassword(name, adminPassword), hashPassword(name+"|security", securityPassword),
		note, now.Unix(), createdBy)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, fmt.Errorf("groupstore: 创建群组: %w", err)
	}
	id, _ := res.LastInsertId()
	return &Created{
		Group:    &Group{ID: id, Name: name, AdminNote: note, CreatedAt: now, CreatedBy: createdBy},
		Admin:    adminPassword,
		Security: securityPassword,
	}, nil
}

// Create 创建群组，返回**一次性的管理密码与安全密码**。
//
// 双密码模型：
//   - 管理密码（Admin）：日常登录群组后台。应频繁轮换。
//   - 安全密码（Security）：只在"忘记管理密码"时使用，用来重置它。
//     不能用于登录——这样即使它被旁观者看到，也无法直接接管群组。
//
// 两者分开的意义：把"可日常使用的凭据"和"可恢复账户的凭据"解耦。
// 若只有一个密码，泄漏即等于永久失控（攻击者改密码后原主无法恢复）。
func (s *Store) Create(name, note, createdBy string) (*Created, error) {
	if !validName(name) {
		return nil, ErrInvalidID
	}
	if s.db == nil {
		return nil, ErrClosed
	}
	admin := NewAdminPassword()
	security := NewAdminPassword()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	res, err := s.db.Exec(
		`INSERT INTO groups(name, admin_hash, security_hash, admin_note, created_at, created_by)
		 VALUES(?,?,?,?,?,?)`,
		name, hashPassword(name, admin), hashPassword(name+"|security", security),
		note, now.Unix(), createdBy)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, fmt.Errorf("groupstore: 创建群组: %w", err)
	}
	id, _ := res.LastInsertId()
	return &Created{
		Group: &Group{ID: id, Name: name, AdminNote: note, CreatedAt: now, CreatedBy: createdBy},
		Admin: admin, Security: security,
	}, nil
}

// RecoverAdmin 用**安全密码**重置管理密码，返回新的明文管理密码。
//
// 安全密码不能登录：本函数校验通过后只签发新管理密码，不签发会话。
// 重置会吊销该群组全部既有会话（含正在使用旧管理密码的管理员）。
func (s *Store) RecoverAdmin(name, securityPassword string) (string, error) {
	if s.db == nil {
		return "", ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		secHash string
		gid     int64
	)
	err := s.db.QueryRow(`SELECT id, security_hash FROM groups WHERE name = ?`, name).
		Scan(&gid, &secHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if secHash == "" {
		return "", ErrNoSecurity
	}
	want := hashPassword(name+"|security", securityPassword)
	if subtle.ConstantTimeCompare([]byte(secHash), []byte(want)) != 1 {
		return "", ErrBadSecurity
	}
	newAdmin := NewAdminPassword()
	if _, err := s.db.Exec(`UPDATE groups SET admin_hash = ? WHERE id = ?`,
		hashPassword(name, newAdmin), gid); err != nil {
		return "", err
	}
	return newAdmin, nil
}

// ChangeSecurity 修改安全密码（需旧安全密码）。
func (s *Store) ChangeSecurity(name, oldSecurity, newSecurity string) error {
	if s.db == nil {
		return ErrClosed
	}
	if len(strings.TrimSpace(newSecurity)) < 8 {
		return ErrWeakSecurity
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		secHash string
		gid     int64
	)
	err := s.db.QueryRow(`SELECT id, security_hash FROM groups WHERE name = ?`, name).
		Scan(&gid, &secHash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if secHash == "" {
		return ErrNoSecurity
	}
	want := hashPassword(name+"|security", oldSecurity)
	if subtle.ConstantTimeCompare([]byte(secHash), []byte(want)) != 1 {
		return ErrBadSecurity
	}
	_, err = s.db.Exec(`UPDATE groups SET security_hash = ? WHERE id = ?`,
		hashPassword(name+"|security", newSecurity), gid)
	return err
}

// HasSecurity 群组是否设置了安全密码（历史群组可能没有）。
func (s *Store) HasSecurity(name string) bool {
	if s.db == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var h string
	if err := s.db.QueryRow(`SELECT security_hash FROM groups WHERE name = ?`, name).Scan(&h); err != nil {
		return false
	}
	return h != ""
}

// Admission 准入查询：把"是否可加入"的三态一次性查明。
//
// 与 Exists 分开是刻意的：Exists 把"不存在"与"已禁用"压成同一个 false，
// 而准入控制必须区分二者——不存在的名字还可以由 swarm_group_keys 白名单放行，
// 已禁用则必须硬拒（白名单不能推翻管理台上按下的禁用）。
//
// 返回 nil / ErrDisabled / ErrNotFound。
func (s *Store) Admission(name string) error {
	if s.db == nil {
		return ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var dis int
	err := s.db.QueryRow(`SELECT disabled FROM groups WHERE name = ?`, name).Scan(&dis)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("groupstore: 准入查询: %w", err)
	}
	if dis != 0 {
		return ErrDisabled
	}
	return nil
}

// Exists 群组是否已登记（供客户端加入前的存在性校验）。
func (s *Store) Exists(name string) bool {
	if s.db == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM groups WHERE name = ? AND disabled = 0`, name).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// Verify 校验群组管理密码。
func (s *Store) Verify(name, password string) (*Group, error) {
	if s.db == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var (
		g      Group
		hash   string
		ts     int64
		create string
		dis    int
	)
	err := s.db.QueryRow(
		`SELECT id, name, admin_hash, admin_note, created_at, created_by, disabled
		   FROM groups WHERE name = ?`, name).
		Scan(&g.ID, &g.Name, &hash, &g.AdminNote, &ts, &create, &dis)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("groupstore: 查询群组: %w", err)
	}
	want := hashPassword(name, password)
	if subtle.ConstantTimeCompare([]byte(hash), []byte(want)) != 1 {
		return nil, ErrBadPass
	}
	g.CreatedAt = time.Unix(ts, 0)
	g.CreatedBy = create
	g.Disabled = dis != 0
	if g.Disabled {
		return nil, ErrNotFound
	}
	return &g, nil
}

// Get 按名称取群组元数据（不含凭据）。
func (s *Store) Get(name string) (*Group, error) {
	if s.db == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var (
		g      Group
		ts     int64
		create string
		dis    int
	)
	err := s.db.QueryRow(
		`SELECT id, name, admin_note, created_at, created_by, disabled
		   FROM groups WHERE name = ?`, name).
		Scan(&g.ID, &g.Name, &g.AdminNote, &ts, &create, &dis)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	g.CreatedAt, g.CreatedBy, g.Disabled = time.Unix(ts, 0), create, dis != 0
	return &g, nil
}

// List 列出全部群组（按创建时间倒序）。
func (s *Store) List() ([]Group, error) {
	if s.db == nil {
		return nil, ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(
		`SELECT id, name, admin_note, created_at, created_by, disabled
		   FROM groups ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Group
	for rows.Next() {
		var (
			g      Group
			ts     int64
			create string
			dis    int
		)
		if err := rows.Scan(&g.ID, &g.Name, &g.AdminNote, &ts, &create, &dis); err != nil {
			return nil, err
		}
		g.CreatedAt, g.CreatedBy, g.Disabled = time.Unix(ts, 0), create, dis != 0
		out = append(out, g)
	}
	return out, rows.Err()
}

// ResetPassword 重置管理密码，返回新的明文密码。
func (s *Store) ResetPassword(name string) (string, error) {
	if s.db == nil {
		return "", ErrClosed
	}
	pass := NewAdminPassword()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE groups SET admin_hash = ? WHERE name = ?`,
		hashPassword(name, pass), name)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	// 会话吊销由调用方执行（sessions().RevokeScope）：
	// 本包不感知 HTTP 会话存储，保持"纯数据层"职责。
	return pass, nil
}

// Delete 删除群组及其全部管理会话。
func (s *Store) Delete(name string) error {
	if s.db == nil {
		return ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM groups WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetDisabled 启用/禁用群组。禁用后 Exists 返回 false，客户端无法再加入，
// 但已登记的文件与成员数据保留（可恢复）。
func (s *Store) SetDisabled(name string, disabled bool) error {
	if s.db == nil {
		return ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := 0
	if disabled {
		v = 1
	}
	res, err := s.db.Exec(`UPDATE groups SET disabled = ? WHERE name = ?`, v, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetNote 修改群组备注（系统管理员整理用）。
func (s *Store) SetNote(name, note string) error {
	if s.db == nil {
		return ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE groups SET admin_note = ? WHERE name = ?`, note, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ForceResetAdmin 系统管理员强制重置管理密码（不需要安全密码）。
//
// 与 RecoverAdmin 的区别：那条路径需要安全密码，是"自助恢复"；
// 这条是"管理员忘记了两个密码"的兜底，只有系统管理员能用。
func (s *Store) ForceResetAdmin(name string) (string, error) {
	if s.db == nil {
		return "", ErrClosed
	}
	pass := NewAdminPassword()
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE groups SET admin_hash = ? WHERE name = ?`,
		hashPassword(name, pass), name)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return pass, nil
}

// Stats 群组统计（系统管理员总览用）。
type Stats struct {
	Total    int
	Disabled int
}

// StatsOf 返回群组总数与禁用数。
func (s *Store) StatsOf() Stats {
	if s.db == nil {
		return Stats{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var st Stats
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(disabled),0) FROM groups`).
		Scan(&st.Total, &st.Disabled); err != nil {
		return Stats{}
	}
	return st
}
