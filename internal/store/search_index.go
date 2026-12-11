package store

import (
	"database/sql"
	"fmt"
)

// The derived keyword index of migration 0025: one contentless FTS5
// trigram table per searched source, kept in step by triggers, read
// only as candidates that filters.go re-checks against the ledger.
// This file is the two operations that fact needs — rebuilding the
// index from the ledger, and noticing when it no longer matches.
// The *_source views the migration created are the one definition
// of what each table holds, so nothing here restates a field list.

// searchIndexSources pairs each trigram table with its source view,
// in migration order. The names are schema, never input.
var searchIndexSources = []struct{ FTS, Source string }{
	{"search_case_fts", "search_case_source"},
	{"search_organization_fts", "search_organization_source"},
	{"search_organization_history_fts", "search_organization_history_source"},
	{"search_attachment_fts", "search_attachment_source"},
	{"search_submission_file_fts", "search_submission_file_source"},
	{"search_submission_link_fts", "search_submission_link_source"},
	{"search_final_link_fts", "search_final_link_source"},
}

// searchIndexMigration is the migration that created the index.
// Check skips the comparison while it is still pending: a database
// from before 0025 has no index to be wrong, and serve applies the
// migration (which populates it) on the next start.
const searchIndexMigration = "0025_search_index.sql"

// SearchIndexCount is one table's row count against its source.
type SearchIndexCount struct {
	Table  string
	Source int
	Index  int
}

// RebuildSearchIndex throws the whole keyword index away and
// rebuilds it from the ledger, in one transaction: a search running
// against the live server sees the old index or the new one, never
// half of each. It is the remedy `shokai check` names when the
// counts disagree, and it is safe to run when they agree — the
// index is derived, so the ledger is the only input and nothing
// else in the database is touched. Each table is optimized after
// repopulating, so the deleted segments do not stay in the file as
// dead weight. The counts it returns are the rebuilt ones.
func (s *Store) RebuildSearchIndex() ([]SearchIndexCount, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, src := range searchIndexSources {
		for _, q := range []string{
			`DELETE FROM ` + src.FTS,
			`INSERT INTO ` + src.FTS + ` (rowid, text) SELECT id, text FROM ` + src.Source,
			`INSERT INTO ` + src.FTS + ` (` + src.FTS + `) VALUES ('optimize')`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return nil, fmt.Errorf("検索索引 %s を作り直せません（索引スキーマ自体が壊れている可能性があります。check の結果を保存し、バックアップからの復旧を検討してください。台帳は変更していません）: %w", src.FTS, err)
			}
		}
	}
	counts, err := searchIndexCounts(tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return counts, nil
}

func searchIndexCounts(db rowQuerier) ([]SearchIndexCount, error) {
	var out []SearchIndexCount
	for _, src := range searchIndexSources {
		c := SearchIndexCount{Table: src.FTS}
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM `+src.Source+`),
			(SELECT COUNT(*) FROM `+src.FTS+`)`).Scan(&c.Source, &c.Index); err != nil {
			return nil, fmt.Errorf("検索索引 %s を数えられません: %w", src.FTS, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// checkSearchIndex compares each trigram table's row count with its
// source view, read-only, and files a problem per disagreement.
//
// Counts are the honest cheap check, and their limit is worth
// stating: triggers keep the index in step in the ledger's own
// transaction, so a count that disagrees means something wrote
// around them or the file is damaged, and a keyword may then miss a
// case it should find. Equal counts do not prove every trigram is
// the current text — only a rebuild proves that, and a rebuild is a
// write, which check never does. Nothing here can leak either way:
// the query re-checks every candidate against the ledger and the
// viewer's visibility, so a wrong index loses results, it does not
// invent or expose them.
func checkSearchIndex(db *sql.DB, report *CheckReport) {
	applied := false
	for _, v := range report.Migrations.Applied {
		applied = applied || v == searchIndexMigration
	}
	if !applied {
		return
	}
	counts, err := searchIndexCounts(db)
	if err != nil {
		report.Problems = append(report.Problems, err.Error())
		return
	}
	report.SearchIndex = counts
	for _, c := range counts {
		if c.Source != c.Index {
			report.Problems = append(report.Problems, fmt.Sprintf(
				"検索索引 %s の行数が台帳と違います（台帳 %d 行、索引 %d 行）。キーワード検索が案件を見落とすことがあります。`shokai rebuild-search` で台帳から作り直してください",
				c.Table, c.Source, c.Index))
		}
	}
}
