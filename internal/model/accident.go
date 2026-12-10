package model

import "time"

// Accident hiding (migration 0018): a submitted file or a
// comment/Q&A post containing a sensitive mistake can be hidden by
// a system administrator, by exact reported ID, without the
// administrator ever reading the case. Hiding masks the content in
// every read path and leaves a tombstone; physical removal happens
// only through the confirmed server purge command.
//
// The reason is a category and nothing else. A free-text detail
// would invite typing the sensitive fact back in, and would then be
// one more field every export must remember to mask.

const (
	HidePersonalData     = "personal_data"     // 個人情報の誤掲載
	HideConfidential     = "confidential"      // 機密情報の誤掲載
	HideWrongDestination = "wrong_destination" // 提出先・宛先の誤り
	HideOtherSensitive   = "other_sensitive"   // その他の機微な誤り
)

// HideReasonCategories lists the categories in display order.
var HideReasonCategories = []string{
	HidePersonalData, HideConfidential, HideWrongDestination, HideOtherSensitive,
}

func ValidHideReasonCategory(c string) bool {
	for _, v := range HideReasonCategories {
		if c == v {
			return true
		}
	}
	return false
}

func HideReasonCategoryLabel(c string) string {
	switch c {
	case HidePersonalData:
		return "個人情報の誤掲載"
	case HideConfidential:
		return "機密情報の誤掲載"
	case HideWrongDestination:
		return "提出先・宛先の誤り"
	case HideOtherSensitive:
		return "その他の機微な誤り"
	}
	return c
}

// AccidentHiding is the tombstone embedded in SubmissionFile and
// Comment. When HiddenAt is set, the store has already blanked the
// content fields (filename, hash, storage name, body): code above
// the store cannot leak what it never received.
type AccidentHiding struct {
	HiddenAt             time.Time // zero = not hidden
	HiddenBy             int64
	HiddenByName         string // joined
	HiddenReasonCategory string
	PurgedAt             time.Time // zero = bytes/body still on the server
}

func (h AccidentHiding) IsHidden() bool { return !h.HiddenAt.IsZero() }

func (h AccidentHiding) HiddenReasonLabel() string {
	return HideReasonCategoryLabel(h.HiddenReasonCategory)
}
