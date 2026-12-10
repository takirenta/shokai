package model

import "testing"

func TestCaseUID(t *testing.T) {
	for _, tc := range []struct {
		c    Case
		want string
	}{
		{Case{ID: 123}, "SHK-000123"},
		{Case{ID: 123, IsPeriodic: true, SeriesID: 42}, "SHK-P42-000123"},
		{Case{ID: 123, IsPeriodic: true}, "SHK-P123-000123"},
		{Case{ID: 123, SeriesID: 42}, "SHK-P42-000123"},
		{Case{ID: 123, PreviousCaseID: 99}, "SHK-P123-000123"},
		{Case{ID: 1234567}, "SHK-1234567"},
		{Case{ID: 1234567, SeriesID: 42}, "SHK-P42-1234567"},
	} {
		if got := tc.c.UID(); got != tc.want {
			t.Errorf("%+v UID = %q, want %q", tc.c, got, tc.want)
		}
	}
}
