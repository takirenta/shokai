package model

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Shokai is the inquiry/submission ledger, not the file transport.
// Excel and similar tools create files; an approval system approves
// and stores them where one exists; mail and other existing routes
// carry them. The ordinary case therefore records an external file
// reference. Storing bytes in Shokai is an explicit per-case
// exception for an organization or case without a suitable existing
// route. Direct form input remains a separate response method for a
// few fixed figures.
const (
	FileHandoffReference = "reference" // 既存経路で受け渡し、Shokaiに参照を記録
	FileHandoffUpload    = "upload"    // 例外：Shokaiにも実体を置ける
)

func ValidFileHandoff(s string) bool {
	return s == FileHandoffReference || s == FileHandoffUpload
}

func FileHandoffLabel(s string) string {
	if s == FileHandoffUpload {
		return "Shokaiへ実体も置ける（例外）"
	}
	return "既存経路で受け渡し、参照を記録"
}

// Routes a file actually took or where its authoritative copy is.
// Shokai connects to none of them.
const (
	ReferenceApprovalSystem = "approval_system"
	ReferenceEmail          = "email"
	ReferenceSharedFolder   = "shared_folder"
	ReferenceNationalSystem = "national_system"
	ReferenceOther          = "other"
)

var ReferenceRoutes = []string{
	ReferenceApprovalSystem, ReferenceEmail, ReferenceSharedFolder,
	ReferenceNationalSystem, ReferenceOther,
}

func ValidReferenceRoute(s string) bool {
	for _, r := range ReferenceRoutes {
		if s == r {
			return true
		}
	}
	return false
}

func ReferenceRouteLabel(s string) string {
	switch s {
	case ReferenceApprovalSystem:
		return "決裁・承認システム"
	case ReferenceEmail:
		return "メール"
	case ReferenceSharedFolder:
		return "共有フォルダ・ストレージ"
	case ReferenceNationalSystem:
		return "国・相手先システム"
	case ReferenceOther:
		return "その他"
	}
	return s
}

// ExternalFileReference identifies a file whose bytes are not in
// Shokai. At least a document number or a location is required;
// neither is fetched or checked for reachability. SHA256, when
// present, is a fingerprint declared by the recording client or
// person. The server never received the bytes and therefore did not
// verify it against them. Without a hash the content is 内容未固定:
// the reference says where/what was named, not which bytes were
// there then. With one, a later copy can be compared to the declared
// fingerprint, but Shokai still has not frozen or verified the file.
type ExternalFileReference struct {
	Route          string
	DocumentNumber string
	Location       string // http(s), UNC, or file URL; may be empty
	Label          string
	FileName       string
	Size           int64
	SHA256         string // empty, or 64 lower-case hex digits
	Note           string
}

func (r ExternalFileReference) RouteLabel() string { return ReferenceRouteLabel(r.Route) }
func (r ExternalFileReference) IsWeb() bool {
	s := strings.ToLower(r.Location)
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}
func (r ExternalFileReference) ContentStatus() string {
	if r.SHA256 == "" {
		return "内容未固定"
	}
	return "申告ハッシュあり（サーバ未検証）"
}
func (r ExternalFileReference) HasHash() bool { return r.SHA256 != "" }

var uncPathRe = regexp.MustCompile(`^\\\\[^\\/:*?"<>|]+\\[^\\/:*?"<>|]+(?:\\[^\\/:*?"<>|]*)*$`)

// ValidateStorageLocation accepts the locations used inside offices:
// http(s), UNC shared-folder paths, and file URLs. It does not fetch
// or otherwise verify the target; the server may have no access to it.
func ValidateStorageLocation(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || utf8.RuneCountInString(s) > 2048 {
		return "", errors.New("保存先が不正です")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", errors.New("保存先が不正です")
		}
	}
	if uncPathRe.MatchString(s) {
		return s, nil
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", errors.New("保存先URLに空白は使えません")
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil {
		return "", errors.New("保存先が不正です（認証情報を含むURLは登録できません）")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", errors.New("保存先URLが不正です")
		}
	case "file":
		if u.Host == "" && !strings.HasPrefix(u.Path, "/") {
			return "", errors.New("保存先URLが不正です")
		}
	default:
		return "", errors.New(`保存先は http(s) URL、UNCパス（\\サーバ\共有\…）、file URLのいずれかにしてください`)
	}
	return s, nil
}

func cleanReferenceField(name, s string, max int) (string, error) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > max {
		return "", fmt.Errorf("%sは%d文字以内にしてください", name, max)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("%sに制御文字は使えません", name)
		}
	}
	return s, nil
}

// NormalizeExternalFileReference validates and canonicalizes one
// reference. An empty route is accepted only for older/internal
// callers that supplied a bare location: UNC/file locations read as
// a shared folder, everything else as other. The web forms always
// ask explicitly.
func NormalizeExternalFileReference(r ExternalFileReference) (ExternalFileReference, error) {
	var err error
	if r.DocumentNumber, err = cleanReferenceField("文書・受付番号", r.DocumentNumber, 200); err != nil {
		return r, err
	}
	if r.Label, err = cleanReferenceField("表示名", r.Label, 200); err != nil {
		return r, err
	}
	if r.FileName, err = cleanReferenceField("ファイル名", r.FileName, 255); err != nil {
		return r, err
	}
	if r.Note, err = cleanReferenceField("参照の備考", r.Note, 1000); err != nil {
		return r, err
	}
	if strings.ContainsAny(r.FileName, `/\`) || r.FileName == "." || r.FileName == ".." {
		return r, errors.New("ファイル名はパスではなく、ファイル名だけにしてください")
	}
	r.Location = strings.TrimSpace(r.Location)
	if r.Location != "" {
		if r.Location, err = ValidateStorageLocation(r.Location); err != nil {
			return r, err
		}
	}
	if r.DocumentNumber == "" && r.Location == "" {
		return r, errors.New("外部ファイル参照には、文書・受付番号または保存先の少なくとも一方が必要です")
	}
	r.Route = strings.TrimSpace(r.Route)
	if r.Route == "" {
		lower := strings.ToLower(r.Location)
		if strings.HasPrefix(r.Location, `\\`) || strings.HasPrefix(lower, "file:") {
			r.Route = ReferenceSharedFolder
		} else {
			r.Route = ReferenceOther
		}
	}
	if !ValidReferenceRoute(r.Route) {
		return r, errors.New("受け渡し・保管経路が不正です")
	}
	if r.Size < 0 {
		return r, errors.New("ファイルサイズは0以上にしてください")
	}
	r.SHA256 = strings.ToLower(strings.TrimSpace(r.SHA256))
	if r.SHA256 != "" {
		if len(r.SHA256) != 64 {
			return r, errors.New("SHA-256は64桁の16進数にしてください")
		}
		for _, c := range r.SHA256 {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return r, errors.New("SHA-256は64桁の16進数にしてください")
			}
		}
	}
	return r, nil
}
