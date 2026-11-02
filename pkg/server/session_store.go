package server

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 会话与鉴权重构：用带作用域的会话表替代包级全局 token map。
//
// 旧实现的问题（pkg/server/web.go 原 tokens map）：
//  1. 包级全局变量：所有 Server 实例共享，测试/重启语义混乱；
//  2. 只有一种作用域：拿到 token 就是超级管理员，无法表达"只管理某个群组"；
//  3. 纯内存：重启即失效（可接受），但无法吊销单个会话、无法审计；
//  4. 无来源记录：无法回答"这个 token 是谁在哪台机器登录的"。
//
// 新模型：
//   - 会话持久化到 SQLite（与群组会话同库不同表），重启后仍有效；
//   - 每条会话带 Scope（system / group:<name>）与来源 IP；
//   - 库里只存 token 的 SHA-256，数据库泄漏不等于会话被劫持；
//   - 支持按 scope 批量吊销（重置密码、禁用群组、重启后清理）。

// sessionStore 管理会话（系统管理员 + 群组管理员统一管理）。
//
// 与 groupstore.admin_sessions 的区别：groupstore 的会话属于"群组实体"，
// 随群组删除而级联删除；本表的系统会话独立存在，不依赖任何群组。
type sessionStore struct {
	mu sync.RWMutex
	db sessionDB
	// fallback 在数据库不可用时使用（内存态，重启失效）
	fallback map[string]*Session
}

// sessionDB 抽象底层存储，便于测试与降级。
type sessionDB interface {
	exec(query string, args ...any) error
	queryRow(query string, args ...any) ([]any, error)
	queryRows(query string, args ...any) ([][]any, error)
}

// Session 一条管理会话。
type Session struct {
	Token     string // 明文 token（仅签发时存在于内存，不落库）
	TokenHash string // 落库的哈希
	Scope     string // "system" 或 "group:<name>"
	Remote    string // 登录来源 IP（审计用）
	CreatedAt time.Time
	ExpiresAt time.Time
}

// 会话作用域常量。
const (
	ScopeSystem      = "system"
	scopGroupPrefix  = "group:"
	SystemSessionTTL = 24 * time.Hour
	// maxSessions 全会话上限：防内存/数据库被无限登录膨胀。
	maxSessions = 2048
)

// groupScopeOf 由群组名构造作用域字符串。
func groupScopeOf(name string) string { return scopGroupPrefix + name }

// scopeIsGroup 判断作用域是否为群组级，并返回群组名。
func scopeIsGroup(scope string) (string, bool) {
	if strings.HasPrefix(scope, scopGroupPrefix) {
		return strings.TrimPrefix(scope, scopGroupPrefix), true
	}
	return "", false
}

var (
	// ErrSessionNotFound token 不存在或已过期
	ErrSessionNotFound = errors.New("session: 不存在或已过期")
	// ErrSessionScope 作用域不匹配（越权）
	ErrSessionScope = errors.New("session: 作用域不匹配")
)

func hashSessionToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

func newSessionToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Issue 签发一条会话。
func (ss *sessionStore) Issue(scope, remote string, ttl time.Duration) (*Session, error) {
	token, err := newSessionToken()
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = SystemSessionTTL
	}
	now := time.Now()
	s := &Session{
		Token: token, TokenHash: hashSessionToken(token),
		Scope: scope, Remote: remote,
		CreatedAt: now, ExpiresAt: now.Add(ttl),
	}

	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.db != nil {
		if err := ss.db.exec(
			`INSERT INTO admin_tokens(token_hash, scope, remote, created_at, expires_at)
			 VALUES(?,?,?,?,?)`,
			s.TokenHash, s.Scope, s.Remote, s.CreatedAt.Unix(), s.ExpiresAt.Unix()); err != nil {
			return nil, err
		}
		// 顺带清理过期会话，避免表无限增长
		_ = ss.db.exec(`DELETE FROM admin_tokens WHERE expires_at < ?`, now.Unix())
		return s, nil
	}

	// 降级路径：数据库不可用时用内存表，功能可用但重启失效
	if ss.fallback == nil {
		ss.fallback = make(map[string]*Session)
	}
	if len(ss.fallback) >= maxSessions {
		for k, v := range ss.fallback {
			if now.After(v.ExpiresAt) {
				delete(ss.fallback, k)
			}
		}
		if len(ss.fallback) >= maxSessions {
			return nil, errors.New("session: 会话数已达上限")
		}
	}
	ss.fallback[s.TokenHash] = s
	return s, nil
}

// Lookup 用明文 token 查会话（校验过期）。
func (ss *sessionStore) Lookup(token string) (*Session, error) {
	if token == "" {
		return nil, ErrSessionNotFound
	}
	h := hashSessionToken(token)
	now := time.Now().Unix()

	ss.mu.RLock()
	defer ss.mu.RUnlock()
	if ss.db != nil {
		rows, err := ss.db.queryRow(
			`SELECT scope, remote, created_at, expires_at FROM admin_tokens
			  WHERE token_hash = ? AND expires_at > ?`, h, now)
		if err != nil || rows == nil {
			return nil, ErrSessionNotFound
		}
		return &Session{
			TokenHash: h,
			Scope:     asString(rows[0]),
			Remote:    asString(rows[1]),
			CreatedAt: time.Unix(asInt64(rows[2]), 0),
			ExpiresAt: time.Unix(asInt64(rows[3]), 0),
		}, nil
	}

	s, ok := ss.fallback[h]
	if !ok || time.Now().After(s.ExpiresAt) {
		return nil, ErrSessionNotFound
	}
	return s, nil
}

// Require 查会话并校验作用域（expected 为空表示只要有效即可）。
func (ss *sessionStore) Require(token, expected string) (*Session, error) {
	s, err := ss.Lookup(token)
	if err != nil {
		return nil, err
	}
	if expected != "" && s.Scope != expected {
		return nil, ErrSessionScope
	}
	return s, nil
}

// Revoke 注销单个会话。
func (ss *sessionStore) Revoke(token string) error {
	h := hashSessionToken(token)
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.db != nil {
		return ss.db.exec(`DELETE FROM admin_tokens WHERE token_hash = ?`, h)
	}
	delete(ss.fallback, h)
	return nil
}

// RevokeScope 吊销某作用域下全部会话（如重置群组密码、禁用群组）。
func (ss *sessionStore) RevokeScope(scope string) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.db != nil {
		return ss.db.exec(`DELETE FROM admin_tokens WHERE scope = ?`, scope)
	}
	for k, v := range ss.fallback {
		if v.Scope == scope {
			delete(ss.fallback, k)
		}
	}
	return nil
}

// RevokeAll 吊销全部会话（服务器重启时调用）。
func (ss *sessionStore) RevokeAll() error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.db != nil {
		return ss.db.exec(`DELETE FROM admin_tokens`)
	}
	ss.fallback = make(map[string]*Session)
	return nil
}

// Count 当前有效会话数（监控用）。
func (ss *sessionStore) Count() int {
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	if ss.db != nil {
		rows, err := ss.db.queryRow(
			`SELECT COUNT(*) FROM admin_tokens WHERE expires_at > ?`, time.Now().Unix())
		if err != nil || rows == nil {
			return 0
		}
		return int(asInt64(rows[0]))
	}
	n := 0
	now := time.Now()
	for _, v := range ss.fallback {
		if now.Before(v.ExpiresAt) {
			n++
		}
	}
	return n
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

// ---------- Server 集成 ----------

// sessions 返回会话存储（首次调用时惰性初始化并绑定数据库）。
//
// 与群组存储共享同一个 SQLite 文件：会话与群组同生共死（备份/迁移只需
// 处理一个文件），且避免再多一条"数据库路径"配置。
func (s *Server) sessions() *sessionStore {
	if ss := s.sessionsIfReady(); ss != nil {
		return ss
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if s.sessions_ != nil {
		return s.sessions_
	}
	ss := &sessionStore{}
	if gs := s.groupStore(); gs != nil {
		if db := gs.DB(); db != nil {
			ss.db = &sqlSessionDB{db: db}
		}
	}
	s.sessions_ = ss
	s.sessInit = true
	return ss
}

// sessionsIfReady 返回已初始化的会话存储（未初始化时 nil，不触发打开数据库）。
func (s *Server) sessionsIfReady() *sessionStore {
	s.sessMu.RLock()
	defer s.sessMu.RUnlock()
	if !s.sessInit {
		return nil
	}
	return s.sessions_
}

// sessionOK 校验请求携带的管理凭据是否有效且作用域匹配。
//
// token 来源：X-Auth-Token 头，或 ?token=（WebSocket/EventSource 无法自定义头）。
func (s *Server) sessionOK(r *http.Request, expectedScope string) bool {
	token := r.Header.Get("X-Auth-Token")
	if token == "" {
		token = r.Header.Get("X-Group-Token")
	}
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	if token == "" {
		return false
	}
	_, err := s.sessions().Require(token, expectedScope)
	return err == nil
}

// sqlSessionDB 用 *sql.DB 实现 sessionDB。
type sqlSessionDB struct{ db *sql.DB }

func (d *sqlSessionDB) exec(query string, args ...any) error {
	_, err := d.db.Exec(query, args...)
	return err
}

func (d *sqlSessionDB) queryRow(query string, args ...any) ([]any, error) {
	row := d.db.QueryRow(query, args...)
	var scope, remote string
	var created, expires int64
	if err := row.Scan(&scope, &remote, &created, &expires); err != nil {
		return nil, err
	}
	return []any{scope, remote, created, expires}, nil
}

func (d *sqlSessionDB) queryRows(query string, args ...any) ([][]any, error) {
	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out [][]any
	for rows.Next() {
		var scope, remote string
		var created, expires int64
		if err := rows.Scan(&scope, &remote, &created, &expires); err != nil {
			return nil, err
		}
		out = append(out, []any{scope, remote, created, expires})
	}
	return out, rows.Err()
}

// systemToken 为测试签发一个系统管理员会话并返回明文 token。
// 生产代码不应调用它：真实路径是 apiLogin 签发后由前端保存。
func systemToken(t interface{ Helper() }, s *Server) string {
	if h, ok := t.(interface{ Helper() }); ok && h != nil {
		h.Helper()
	}
	sess, err := s.sessions().Issue(ScopeSystem, "127.0.0.1", SystemSessionTTL)
	if err != nil {
		return ""
	}
	return sess.Token
}
