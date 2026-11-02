package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 客户端侧群组准入校验。
//
// 为什么需要在客户端再校验一遍：服务器在 /swarm/presence 与 /swarm/register
// 上已经强制"群组必须已创建"，但那时调用方往往已经读完了整个文件、
// 算完了整包 SHA-256（大文件是分钟级）。先问一次服务器，能让调用方在
// 付出这些代价之前就拿到明确错误。
//
// 本函数是**尽力而为的前置检查**，不替代服务端校验：群组可能在检查通过后
// 被删除，真正的权威判定始终在服务端。

// ErrGroupNotRegistered 群组未在服务器登记（需先由作者创建）。
var ErrGroupNotRegistered = errors.New("群组未登记：请先由作者在服务器创建该群组")

// groupCheckClient 专用短超时客户端：这是交互路径上的前置检查，
// 不应让调用方在一个无响应的服务器上卡满默认超时。
var groupCheckClient = &http.Client{Timeout: 10 * time.Second}

// EnsureGroup 确认群组已在服务器登记。
//
// 返回 nil 表示可以继续；返回 ErrGroupNotRegistered 表示服务器明确拒绝；
// 其他错误表示无法判定（网络不通/服务器不可用）——此时**不阻断**，
// 让后续真实操作去暴露问题，避免把网络抖动误报成"群组不存在"。
func (n *Node) EnsureGroup(groupKey string) error {
	groupKey = strings.TrimSpace(groupKey)
	if groupKey == "" {
		return errors.New("ensure group: 群组密钥不能为空")
	}
	base := n.trackerURL()
	if base == "" {
		return errors.New("ensure group: 未配置 tracker URL")
	}
	// 专用存在性端点：/api/group?qz= 对任何群组名都返回 200（它是公开查询页），
	// 不能用来判断存在性。这里问的是权威答案，且响应体只有一个布尔值。
	u := fmt.Sprintf("%s/api/group/exists?qz=%s", base, url.QueryEscape(groupKey))
	resp, err := groupCheckClient.Get(u)
	if err != nil {
		// 网络层失败：无法判定，放行（真正的校验在服务端）
		n.logIf("ensure group: 无法确认群组 %q 是否存在（将交由服务端判定）: %v", groupKey, err)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		var out struct {
			Allowed bool `json:"allowed"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out); err != nil {
			// 响应不可解析：无法判定，放行交由服务端最终裁决
			n.logIf("ensure group: 无法解析存在性响应: %v", err)
			return nil
		}
		if !out.Allowed {
			return ErrGroupNotRegistered
		}
		return nil
	case http.StatusForbidden, http.StatusBadRequest:
		return ErrGroupNotRegistered
	case http.StatusNotFound:
		// 服务端没有该端点（旧版本 / 未挂载）：无法判定，放行。
		// 真正的准入判定仍在服务端，这里只做尽力而为的前置检查。
		n.logIf("ensure group: 服务端未提供存在性查询端点，跳过前置校验")
		return nil
	default:
		// 5xx / 429 等：服务器暂时不可用，不应据此断定群组不存在
		n.logIf("ensure group: 服务器返回 %d，无法确认群组 %q", resp.StatusCode, groupKey)
		return nil
	}
}

// logIf 安全日志：Node 可能由测试或以零值构造（logf 未设置）。
// 前置校验是尽力而为的附加检查，不应因为缺日志函数而 panic。
func (n *Node) logIf(format string, args ...any) {
	if n.logf != nil {
		n.logf(format, args...)
	}
}
