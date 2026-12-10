//go:build windows

package store

import (
	"syscall"
	"unsafe"
)

var getDiskFreeSpaceExW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

// diskSpace reports total and available bytes of the volume holding
// dir (available respects quotas, which is the number that matters
// when a backup is about to fill it).
func diskSpace(dir string) (total, available int64, ok bool) {
	path, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, false
	}
	var avail, tot, free uint64
	r, _, _ := getDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(path)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&tot)),
		uintptr(unsafe.Pointer(&free)),
	)
	if r == 0 {
		return 0, 0, false
	}
	return int64(tot), int64(avail), true
}
