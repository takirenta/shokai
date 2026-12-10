//go:build !linux && !darwin && !windows

package store

// diskSpace is not implemented on this platform; capacity reporting
// then shows what Shokai uses and says the disk size is unknown.
func diskSpace(dir string) (total, available int64, ok bool) { return 0, 0, false }
