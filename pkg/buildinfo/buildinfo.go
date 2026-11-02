// Package buildinfo 提供二进制构建信息（版本 / 提交 / 构建时间）。
//
// 三个变量由链接器注入，默认值为开发构建标识：
//
//	go build -ldflags "\
//	  -X p2p/pkg/buildinfo.Version=1.2.3 \
//	  -X p2p/pkg/buildinfo.Commit=abc1234 \
//	  -X p2p/pkg/buildinfo.BuildTime=2026-09-30T12:00:00Z"
//
// 未注入时 Version 为 "dev"——便于从 `-version` 输出与 /healthz 一眼区分
// 官方发行版与本地临时构建，避免"部署的是哪个版本"含糊不清。
package buildinfo

import (
	"fmt"
	"runtime"

	"p2p/pkg/wire"
)

var (
	// Version 语义化版本号（由 -ldflags -X 注入）。
	Version = "dev"
	// Commit 构建所用 git 提交（短哈希，由 -ldflags -X 注入）。
	Commit = ""
	// BuildTime RFC3339 构建时间（由 -ldflags -X 注入）。
	BuildTime = ""
)

// String 返回单行构建信息，用于 `-version` 与日志。
// 未注入的可选字段自动省略。
func String() string {
	s := "p2p " + Version
	if Commit != "" {
		s += " (" + Commit + ")"
	}
	if BuildTime != "" {
		s += " built " + BuildTime
	}
	return s + " " + runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH
}

// ProtocolVersion 是线上协议版本，与 buildinfo.Version（发行版本号）无关。
// 两者不要混用：协议版本变化才意味着不兼容。
//
// 唯一真源在 pkg/wire.ProtocolVersion——这里只是别名，不要在这里重新定义数值。
const ProtocolVersion = wire.ProtocolVersion

// Compat 返回 "<发行版本> proto=<协议版本>"，供管理台与日志展示。
func Compat() string {
	return fmt.Sprintf("%s proto=%d", Version, ProtocolVersion)
}
