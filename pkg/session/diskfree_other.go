//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd

package session

import "errors"

// freeSpace 不支持的平台：返回错误，调用方据此跳过磁盘空间预检
// （容量检查是可选加固，不应因平台缺实现而阻塞文件接收）。
func freeSpace(path string) (uint64, error) {
	return 0, errors.New("disk free space check not supported on this platform")
}
