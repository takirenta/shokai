package web

import (
	"bytes"
	"encoding/json"
	"testing"
)

type countingWriter struct {
	bytes.Buffer
	writes int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return w.Buffer.Write(p)
}

// The streamed full export is byte-for-byte the old
// MarshalIndent(fullExport) — same keys, order, empty arrays and
// indentation — and items reach the writer as they are produced,
// not as one finished buffer.
func TestStreamFullExportEquivalence(t *testing.T) {
	want := fullExport{
		Format: "shokai-full-export", Version: exportFormatVersion, ExportedAt: "2026-12-11T00:00:00Z",
		Organizations: []orgJSON{{ID: 1, Name: "企画係<>&", FormerNames: []formerNameJSON{{OldName: "旧係"}}}},
		Users:         []userJSON{{ID: 2, OrgID: 1, Name: "職員", Role: "staff"}},
		Cases:         []caseJSON{{ID: 3, Title: "照会\n件名"}, {ID: 4, Title: "次"}},
		Recipients:    []recipientJSON{},
		Questions:     []questionJSON{{ID: 5, CaseID: 3, Label: "項目"}},
		Answers:       []answerJSON{},
		Comments:      []commentJSON{{ID: 6, CaseID: 3, Body: "本文"}},
		Attachments:   []attachmentJSON{},
		Submissions: []submissionJSON{{ID: 7, Files: []submissionFileJSON{},
			Links: []submissionLinkJSON{{ID: 8, Route: "approval_system", DocumentNumber: "決裁-1"}}}},
		FormSubmissions:  []formSubmissionJSON{{ID: 9, Values: map[string]string{"5": "値"}}},
		FinalSubmissions: []finalSubmissionJSON{},
		AuditLog:         []auditJSON{{ID: 10, Action: "case.create", EntityType: "case", EntityID: 3}},
	}
	items := func(list []any) func(func(any) error) error {
		return func(emit func(any) error) error {
			for _, v := range list {
				if err := emit(v); err != nil {
					return err
				}
			}
			return nil
		}
	}
	sections := []exportSection{
		{key: "organizations", load: items([]any{want.Organizations[0]})},
		{key: "users", load: items([]any{want.Users[0]})},
		{key: "cases", load: items([]any{want.Cases[0], want.Cases[1]})},
		{key: "recipients", load: items(nil)},
		{key: "questions", load: items([]any{want.Questions[0]})},
		{key: "answers", load: items(nil)},
		{key: "comments", load: items([]any{want.Comments[0]})},
		{key: "attachments", load: items(nil)},
		{key: "submissions", load: items([]any{want.Submissions[0]})},
		{key: "form_submissions", load: items([]any{want.FormSubmissions[0]})},
		{key: "final_submissions", load: items(nil)},
		{key: "audit_log", load: items([]any{want.AuditLog[0]})},
	}
	w := &countingWriter{}
	// A later section must find earlier bytes already written.
	orig := sections[len(sections)-1].load
	sections[len(sections)-1].load = func(emit func(any) error) error {
		if w.Len() == 0 || !bytes.Contains(w.Bytes(), []byte("決裁-1")) {
			t.Error("nothing streamed before the last section loaded")
		}
		return orig(emit)
	}
	if err := streamFullExport(w, want.ExportedAt, sections); err != nil {
		t.Fatal(err)
	}
	expected, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(w.Bytes(), expected) {
		t.Fatalf("streamed export differs:\n%s\n--- want\n%s", w.Bytes(), expected)
	}
	if !json.Valid(w.Bytes()) {
		t.Fatal("invalid JSON")
	}
	if w.writes <= len(sections) {
		t.Fatalf("only %d writes; not incremental", w.writes)
	}
}
