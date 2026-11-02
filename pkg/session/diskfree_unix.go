//go:build linux || darwin || freebsd || netbsd || openbsd

package session

import "golang.org/x/sys/unix"

// freeSpace 返回 path 所在文件系统的可用字节数。
// 用 Bavail（非特权用户可用块）而不是 Bfree：后者包含 root 保留块，
// 按 Bfree 判定"够放"会在真正写满时失败。
func freeSpace(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	bsize := uint64(st.Bsize)
	if bsize == 0 {
		bsize = 4096
	}
	return uint64(st.Bavail) * bsize, nil
}
