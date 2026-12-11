package model

import (
	"strings"
	"testing"
)

func TestCaseCode(t *testing.T) {
	for _, s := range []string{"SHK-000123", "shk-p42-000123", "SHK-1234567"} {
		if !ValidCaseUID(s) {
			t.Errorf("%q should be a UID", s)
		}
	}
	for _, s := range []string{"", "123", "SHK-123", "SHK-P0-000123",
		"SHK-000123x", "xSHK-000123", "[SHK-000123]"} {
		if ValidCaseUID(s) {
			t.Errorf("%q should not be a whole UID", s)
		}
	}
	got := CaseUIDsInText("Re: [shk-000007] 件名（SHK-000007の続き、SHK-P3-000009も）")
	if strings.Join(got, ",") != "SHK-000007,SHK-P3-000009" {
		t.Errorf("uids %v", got)
	}
	c := Case{ID: 7, Title: " 売上\t実績\n照会 "}
	if s := CaseSubjectLine(c, "催促"); s != "[SHK-000007]【催促】 売上 実績 照会" {
		t.Errorf("subject %q", s)
	}
}
