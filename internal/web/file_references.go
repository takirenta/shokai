package web

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"shokai/internal/model"
)

// External file references are the ordinary web flow. The browser
// may hash a local file, but that input has no form name: only the
// metadata fields below are submitted. The store validates again.

func parseExternalReferences(r *http.Request) ([]model.ExternalFileReference, error) {
	fields := map[string][]string{}
	n := 0
	for _, name := range []string{"route", "document_number", "location", "label", "file_name", "size", "sha256", "note"} {
		fields[name] = r.Form["ref_"+name]
		if len(fields[name]) > n {
			n = len(fields[name])
		}
	}
	at := func(name string, i int) string {
		if i < len(fields[name]) {
			return strings.TrimSpace(fields[name][i])
		}
		return ""
	}
	var out []model.ExternalFileReference
	for i := 0; i < n; i++ {
		ref := model.ExternalFileReference{
			Route: at("route", i), DocumentNumber: at("document_number", i),
			Location: at("location", i), Label: at("label", i), FileName: at("file_name", i),
			SHA256: at("sha256", i), Note: at("note", i),
		}
		sizeText := at("size", i)
		if ref.DocumentNumber == "" && ref.Location == "" && ref.Label == "" && ref.FileName == "" &&
			sizeText == "" && ref.SHA256 == "" && ref.Note == "" {
			continue // an untouched row; its route select has a default
		}
		if ref.Route == "" {
			// The screens ask explicitly (a placeholder, not a silent
			// default), so a filled row without a route is a form
			// error here rather than the model's old-caller guess.
			return nil, fmt.Errorf("外部ファイル参照%dの受け渡し・保管経路を選んでください", i+1)
		}
		if sizeText != "" {
			size, err := strconv.ParseInt(sizeText, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("外部ファイル参照%dのサイズは0以上の整数（バイト）にしてください", i+1)
			}
			ref.Size = size
		}
		normalized, err := model.NormalizeExternalFileReference(ref)
		if err != nil {
			return nil, fmt.Errorf("外部ファイル参照%d：%s", i+1, err.Error())
		}
		out = append(out, normalized)
	}
	// Old forms/clients that post a bare storage link still record the
	// same honest, hash-less reference.
	locs, labels := r.Form["link_location"], r.Form["link_label"]
	for i, raw := range locs {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		label := ""
		if i < len(labels) {
			label = labels[i]
		}
		ref, err := model.NormalizeExternalFileReference(model.ExternalFileReference{Location: raw, Label: label})
		if err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	if len(out) > 10 {
		return nil, fmt.Errorf("1回に記録できる外部ファイル参照は10件までです")
	}
	return out, nil
}

func externalReferenceKind(r model.ExternalFileReference) string {
	if r.SHA256 == "" {
		return "外部ファイル参照（内容未固定・実体はShokaiにありません）"
	}
	return "外部ファイル参照（申告ハッシュあり・サーバ未検証・実体はShokaiにありません）"
}

// externalReferenceText is the one-line CSV/manifest form. It states
// the limits every time: a declared hash is not a server verification
// and a ZIP/backup does not contain these bytes.
func externalReferenceText(r model.ExternalFileReference) string {
	parts := []string{"経路：" + r.RouteLabel()}
	if r.DocumentNumber != "" {
		parts = append(parts, "文書・受付番号："+r.DocumentNumber)
	}
	if r.Location != "" {
		parts = append(parts, "保存先："+r.Location)
	}
	if r.Label != "" {
		parts = append(parts, "表示名："+r.Label)
	}
	if r.FileName != "" {
		parts = append(parts, "ファイル名："+r.FileName)
	}
	parts = append(parts, fmt.Sprintf("申告サイズ：%d", r.Size))
	if r.SHA256 != "" {
		parts = append(parts, "申告SHA-256："+r.SHA256+"（サーバは実体を受け取っておらず未検証）")
	} else {
		parts = append(parts, "内容未固定（ハッシュなし）")
	}
	if r.Note != "" {
		parts = append(parts, "備考："+r.Note)
	}
	parts = append(parts, "実体はShokaiにありません")
	return strings.Join(parts, "／")
}

// --- The one-field paste -----------------------------------------------
//
// The ordinary submission is one thing the person already has on
// the clipboard: a document number from the approval system, or a
// URL / UNC path. Asking them to first decide which of two fields
// it belongs in, and then re-choose a route that has not changed
// in a year, is the burden this removes. Classification stays
// conservative — only shapes that cannot be a document number are
// locations:
//
//   - a URL (any scheme://, plus file: and the schemes that must
//     never be recorded as a "document number"), a UNC or other
//     backslash path, a drive path, or an absolute /path is a
//     location, and goes through the existing location validation
//     unchanged. A drive path or ftp URL is therefore refused with
//     the usual message, never quietly filed as a number.
//   - everything else — 福環第123号, DOC:2026-1, A/2026/123 — is a
//     document number.
//
// The route is inferred only where the shape settles it: a UNC path
// or file URL is a shared folder, whatever the select says (the
// screen states this). An https URL could be the approval system, a
// national system or a storage service, so it and a document number
// use the selected route, which the screen prefills from the
// remembered one. No selection is an error, not a guess.

var (
	pasteURLRe   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)
	pasteDriveRe = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

func pastedIsLocation(s string) bool {
	lower := strings.ToLower(s)
	for _, scheme := range []string{"file:", "javascript:", "data:", "ftp:", "mailto:"} {
		if strings.HasPrefix(lower, scheme) {
			return true
		}
	}
	return strings.HasPrefix(s, `\`) || strings.HasPrefix(s, "/") ||
		pasteURLRe.MatchString(s) || pasteDriveRe.MatchString(s)
}

// parsePastedReference reads the paste field. nil, nil is an empty
// field: the manual rows, a carried set or an upload exception may
// be the whole submission.
func parsePastedReference(raw, selectedRoute string) (*model.ExternalFileReference, error) {
	s := strings.TrimSpace(raw)
	// Explorer's "copy as path" wraps the path in double quotes.
	if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if s == "" {
		return nil, nil
	}
	if strings.ContainsAny(s, "\r\n") {
		return nil, fmt.Errorf("貼り付け欄には、文書・受付番号または保存先を1件だけ入れてください（複数件は詳細入力を使ってください）")
	}
	ref := model.ExternalFileReference{Route: strings.TrimSpace(selectedRoute)}
	if pastedIsLocation(s) {
		// Validate before asking about the route, so an unusable
		// path is reported as itself.
		loc, err := model.ValidateStorageLocation(s)
		if err != nil {
			return nil, fmt.Errorf("貼り付けた保存先：%s", err.Error())
		}
		ref.Location = loc
		if strings.HasPrefix(s, `\\`) || strings.HasPrefix(strings.ToLower(s), "file:") {
			ref.Route = model.ReferenceSharedFolder
		}
	} else {
		ref.DocumentNumber = s
	}
	if ref.Route == "" {
		return nil, fmt.Errorf("貼り付けた参照の受け渡し・保管経路を選んでください（UNCパスとfile URLだけは共有フォルダとして自動で記録します）")
	}
	normalized, err := model.NormalizeExternalFileReference(ref)
	if err != nil {
		return nil, fmt.Errorf("貼り付けた参照：%s", err.Error())
	}
	return &normalized, nil
}

// sameReferenceIdentity reports whether two references name the
// same document number or the same location. It guards only the
// paste field against the manual rows and the carried set: both
// fields filled with different things is two references, recorded
// as two, but the same thing typed twice is an error the person
// resolves, never a silent duplicate or a silent drop.
func sameReferenceIdentity(a, b model.ExternalFileReference) bool {
	return a.DocumentNumber != "" && a.DocumentNumber == b.DocumentNumber ||
		a.Location != "" && a.Location == b.Location
}
