package store

import "fmt"

// Disk-space warning, shared by the admin system screen and
// `shokai check` so the two never disagree about when the disk is
// a problem.
//
// Fixed thresholds, deliberately not settings: an office server
// that has to be told what "nearly full" means will be told after
// it fills. Both a share and an absolute amount, because each
// alone misjudges one end — 10% of a 4 TB volume is 400 GB of
// headroom nobody needs warned about in absolute terms, and 5 GiB
// on a small virtual disk can be most of what is left of a share
// that still looks comfortable:
//
//   - warning:  available < 10% of the volume OR < 5 GiB
//   - critical: available < 5% of the volume OR < 1 GiB
//
// Strictly below: exactly 10%, 5%, 5 GiB or 1 GiB is the level
// above. Check reports a warning as a warning (exit code stays
// clean) and critical as a problem, so a scheduled check fails
// while there is still room to act; the system screen shows the
// same sentence. Unknown disk information (a platform without
// diskSpace, a zero or nonsensical total) is neither: the screens
// already say the disk size cannot be read, and inventing a
// warning from no numbers would train people to ignore it.

// diskSpaceOf is the platform diskSpace, behind a variable so the
// store tests are not hostage to the host's disk: a test runner
// whose temporary directory is a 512 MB volume is under the 1 GiB
// critical line before Shokai writes a byte, and "this data
// directory is clean" must not depend on that. Tests state the
// disk they mean; production always reads the real one.
var diskSpaceOf = diskSpace

// DiskSpaceLevel is how much room the data directory's volume has.
type DiskSpaceLevel string

const (
	DiskSpaceUnknown  DiskSpaceLevel = "unknown"
	DiskSpaceOK       DiskSpaceLevel = "ok"
	DiskSpaceWarning  DiskSpaceLevel = "warning"
	DiskSpaceCritical DiskSpaceLevel = "critical"
)

// The absolute thresholds (see the file comment). HumanBytes
// renders them as 5.0 GB / 1.0 GB, which is how the screens state
// them.
const (
	DiskWarningBytes  = 5 << 30 // 5 GiB
	DiskCriticalBytes = 1 << 30 // 1 GiB
)

// DiskSpaceLevel judges the capacity's disk numbers.
func (c Capacity) DiskSpaceLevel() DiskSpaceLevel {
	if !c.DiskKnown || c.DiskTotal <= 0 || c.DiskAvailable < 0 {
		return DiskSpaceUnknown
	}
	// available*share < total, judged as available below the
	// ceiling of total/share so a total that does not divide evenly
	// is exact and no multiplication can overflow.
	below := func(share int64) bool {
		return c.DiskAvailable < (c.DiskTotal-1)/share+1
	}
	switch {
	case below(20), c.DiskAvailable < DiskCriticalBytes:
		return DiskSpaceCritical
	case below(10), c.DiskAvailable < DiskWarningBytes:
		return DiskSpaceWarning
	}
	return DiskSpaceOK
}

// DiskSpaceMessage is the one Japanese sentence the system screen
// and check both show for a warning or critical disk, "" when the
// disk is fine or unreadable.
func (c Capacity) DiskSpaceMessage() string {
	level := c.DiskSpaceLevel()
	if level != DiskSpaceWarning && level != DiskSpaceCritical {
		return ""
	}
	share := float64(c.DiskAvailable) / float64(c.DiskTotal) * 100
	if level == DiskSpaceCritical {
		return fmt.Sprintf("ディスクの空き容量が危険な水準です：空き %s（全体 %s の %.1f%%）。"+
			"空きが全体の5%%未満または1 GB未満になっています。アップロードやバックアップが失敗する前に、容量を空けるかデータディレクトリを移してください",
			HumanBytes(c.DiskAvailable), HumanBytes(c.DiskTotal), share)
	}
	return fmt.Sprintf("ディスクの空き容量が少なくなっています：空き %s（全体 %s の %.1f%%）。"+
		"空きが全体の10%%未満または5 GB未満です。早めに容量の確保を検討してください",
		HumanBytes(c.DiskAvailable), HumanBytes(c.DiskTotal), share)
}
