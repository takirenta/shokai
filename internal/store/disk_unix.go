//go:build linux || darwin

package store

import "syscall"

// diskSpace reports total and available bytes of the filesystem
// holding dir. Available is what an unprivileged process may use
// (Bavail), not the raw free count.
func diskSpace(dir string) (total, available int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	bs := int64(st.Bsize)
	return int64(st.Blocks) * bs, int64(st.Bavail) * bs, true
}
