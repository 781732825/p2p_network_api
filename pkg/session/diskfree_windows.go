//go:build windows

package session

import "golang.org/x/sys/windows"

// freeSpace 返回 path 所在卷的可用字节数。
// 用 GetDiskFreeSpaceEx 而不是先 stat 再估算：后者在配额/稀疏卷上不准。
func freeSpace(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var freeForCaller, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeForCaller, &total, &totalFree); err != nil {
		return 0, err
	}
	// freeForCaller 考虑调用者的配额，对"能不能写"最有意义
	return freeForCaller, nil
}
