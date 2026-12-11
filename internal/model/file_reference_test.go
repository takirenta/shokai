package model

import (
	"strings"
	"testing"
)

func TestNormalizeExternalFileReference(t *testing.T) {
	hash := strings.Repeat("AB", 32)
	got, err := NormalizeExternalFileReference(ExternalFileReference{
		Route: ReferenceApprovalSystem, DocumentNumber: " 決裁-1 ", FileName: "回答.xlsx",
		Size: 12, SHA256: hash,
	})
	if err != nil || got.DocumentNumber != "決裁-1" || got.SHA256 != strings.ToLower(hash) ||
		got.ContentStatus() != "申告ハッシュあり（サーバ未検証）" {
		t.Fatalf("document reference %+v %v", got, err)
	}
	for _, tc := range []struct {
		loc, route string
	}{
		{`\\server\share\a.xlsx`, ReferenceSharedFolder},
		{"file://server/share/a.xlsx", ReferenceSharedFolder},
		{"https://example.jp/a.xlsx", ReferenceOther},
	} {
		got, err = NormalizeExternalFileReference(ExternalFileReference{Location: tc.loc})
		if err != nil || got.Route != tc.route || got.ContentStatus() != "内容未固定" {
			t.Errorf("%q = %+v %v", tc.loc, got, err)
		}
	}
	bad := []ExternalFileReference{
		{Route: ReferenceEmail},
		{Route: "carrier_pigeon", DocumentNumber: "1"},
		{Route: ReferenceEmail, Location: "javascript:alert(1)"},
		{Route: ReferenceEmail, Location: "https://user:pass@example.jp/a"},
		{Route: ReferenceEmail, DocumentNumber: "1\n2"},
		{Route: ReferenceEmail, DocumentNumber: strings.Repeat("文", 201)},
		{Route: ReferenceEmail, DocumentNumber: "1", Note: strings.Repeat("x", 1001)},
		{Route: ReferenceEmail, DocumentNumber: "1", Size: -1},
		{Route: ReferenceEmail, DocumentNumber: "1", SHA256: strings.Repeat("a", 63)},
		{Route: ReferenceEmail, DocumentNumber: "1", SHA256: strings.Repeat("g", 64)},
		{Route: ReferenceEmail, DocumentNumber: "1", FileName: "../a.xlsx"},
		{Route: ReferenceEmail, DocumentNumber: "1", FileName: `dir\a.xlsx`},
	}
	for i, ref := range bad {
		if _, err := NormalizeExternalFileReference(ref); err == nil {
			t.Errorf("bad %d accepted: %+v", i, ref)
		}
	}
}
