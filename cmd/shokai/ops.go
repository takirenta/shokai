package main

import (
	"flag"
	"fmt"
	"runtime"
	"strings"

	"shokai/internal/store"
	"shokai/internal/version"
)

// The operations commands: backup, check, version, rebuild-search. Scheduling is
// deliberately not built in — cron or Task Scheduler runs these,
// they exit nonzero when something is wrong, and that is the whole
// contract a scheduler needs. The work itself lives in
// internal/store/backup.go and check.go; this file is flags and
// printing.

// runBackup takes one snapshot into a backup root.
func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	to := fs.String("to", "", "backup root directory (required; one timestamped snapshot is added per run, outside the data directory)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "使い方: shokai backup -to <バックアップ先> [-db shokai.db]\n\n"+
			"サーバーを止めずに、データベースと添付・提出ファイルのスナップショットを\n"+
			"<バックアップ先>/<日時>/ に1つ追加します。既存のスナップショットは上書きしません。\n"+
			"変わっていないファイルは前回のスナップショットとハードリンクで共有します。\n"+
			"問題のあるファイルがあれば、スナップショットに記録したうえで終了コード1で終わります。\n\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if *to == "" {
		fs.Usage()
		return fmt.Errorf("-to は必須です")
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	result, err := store.Backup(*dbPath, *to, store.BackupOptions{})
	if result != nil {
		m := result.Manifest
		fmt.Printf("バックアップしました: %s\n", result.Dir)
		fmt.Printf("ファイル %d 件（コピー %d、ハードリンク %d）、孤立ファイル %d 件は含めていません、中身を破棄済みの行 %d 件、外部参照 %d 件（メタデータのみ。実体はShokaiにもこのバックアップにもありません）\n",
			len(m.Files), m.FilesCopied, m.FilesHardlinked, m.OrphansExcluded, m.SkippedEmpty, m.ExternalReferences)
		for _, p := range m.Problems {
			fmt.Printf("問題: %s\n", p)
		}
	}
	return err
}

// runCheck examines a data directory read-only and fails on problems.
func runCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	quick := fs.Bool("quick", false, "skip integrity_check and SHA-256 hashing")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "使い方: shokai check [-db shokai.db] [-quick]\n\n"+
			"データベースとファイルを読み取り専用で検査します（マイグレーションは適用しません）。\n"+
			"データベースの読み取りは1つのスナップショットで、ディスク上のファイルはその外です。\n"+
			"整合性・外部キー・マイグレーション状態・検索索引の行数・ファイルの欠落／孤立／サイズ／SHA-256・容量を見て、\n"+
			"問題があれば終了コード1で終わります。稼働中のサーバーにも、バックアップの\n"+
			"スナップショットにも実行できます。\n\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	report, err := store.Check(*dbPath, store.CheckOptions{Quick: *quick})
	if err != nil {
		return err
	}
	printCheckReport(report, *quick)
	if !report.OK() {
		return fmt.Errorf("%d 件の問題があります", len(report.Problems))
	}
	return nil
}

func printCheckReport(r *store.CheckReport, quick bool) {
	fmt.Printf("データベース: %s\n", r.DBPath)
	state := r.Migrations
	fmt.Printf("マイグレーション: 適用済み %d 件", len(state.Applied))
	if latest := state.LatestApplied(); latest != "" {
		fmt.Printf("（最新 %s）", latest)
	}
	if len(state.Pending) > 0 {
		fmt.Printf("、未適用 %d 件", len(state.Pending))
	}
	if len(state.Unknown) > 0 {
		fmt.Printf("、このバイナリが知らないもの %d 件", len(state.Unknown))
	}
	fmt.Println()
	if r.IntegrityRan {
		if r.IntegrityOK {
			fmt.Println("integrity_check: ok")
		} else {
			fmt.Println("integrity_check: 問題あり（下記）")
		}
	} else {
		fmt.Println("integrity_check: 省略（-quick）")
	}
	if r.SearchIndex != nil {
		rows, wrong := 0, 0
		for _, c := range r.SearchIndex {
			rows += c.Index
			if c.Source != c.Index {
				wrong++
			}
		}
		fmt.Printf("検索索引: %d 表 %d 行", len(r.SearchIndex), rows)
		if wrong > 0 {
			fmt.Printf("（%d 表が台帳と行数不一致。下記）", wrong)
		} else {
			fmt.Print("（台帳と行数一致）")
		}
		fmt.Println()
	}
	fmt.Printf("ファイル: 参照 %d 件、問題なし %d 件、SHA-256 照合済み %d 件、サイズのみ照合 %d 件（ハッシュ未記録の旧添付など。中身は照合できていません）、中身を破棄済みの行 %d 件、外部参照 %d 件（実体は検査していません）、孤立 %d 件\n",
		r.FilesReferenced, r.FilesOK, r.HashesVerified, r.SizeOnly, r.SkippedEmpty, r.ExternalReferences, r.Orphans)
	if quick {
		fmt.Println("SHA-256: 省略（-quick）")
	}
	c := r.Capacity
	fmt.Printf("容量: データベース %s", store.HumanBytes(c.DBBytes))
	if c.WALBytes > 0 {
		fmt.Printf("（WAL %s）", store.HumanBytes(c.WALBytes))
	}
	fmt.Printf("、添付・提出ファイル %s（%d ファイル）", store.HumanBytes(c.AttachmentBytes), c.AttachmentFiles)
	if c.DiskKnown {
		fmt.Printf("、ディスク空き %s ／ 全体 %s", store.HumanBytes(c.DiskAvailable), store.HumanBytes(c.DiskTotal))
	} else {
		fmt.Print("、ディスク空きはこの環境では取得できません")
	}
	fmt.Println()
	for _, w := range r.Warnings {
		fmt.Printf("注意: %s\n", w)
	}
	for _, p := range r.Problems {
		fmt.Printf("問題: %s\n", p)
	}
	if r.OK() {
		fmt.Println("問題はありません。")
	}
}

// runVersion prints which build this is, honestly (internal/version).
func runVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "使い方: shokai version\n\nこのバイナリのバージョンを表示します。\n")
	}
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	info := version.Get()
	fmt.Printf("shokai %s\n", info.String())
	if info.Commit != "" {
		fmt.Printf("commit: %s\n", info.Commit)
	}
	if info.BuildTime != "" {
		fmt.Printf("commit time: %s\n", info.BuildTime)
	}
	fmt.Printf("build: %s %s/%s\n", info.GoVersion, runtime.GOOS, runtime.GOARCH)
	return nil
}

// runPurgeHidden is the only physical-deletion path for accident
// hiding. Without the exact confirmation it only counts and refuses.
func runPurgeHidden(args []string) error {
	fs := flag.NewFlagSet("purge-hidden", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	confirm := fs.String("confirm", "", "type PURGE-HIDDEN to physically delete hidden content")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "使い方: shokai purge-hidden [-db shokai.db] -confirm PURGE-HIDDEN\n\n"+
			"事故対応で非表示にした提出ファイルの実体、外部参照のメタデータ、コメント本文を物理削除します。\n"+
			"墓標と監査ログは残ります。既存のバックアップやスナップショットは消えません。\n"+
			"法務・事務ホールド中の案件は対象外で、件数にも入りません。\n"+
			"-confirm PURGE-HIDDEN がなければ件数だけを表示して実行しません。\n\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	files, comments, err := st.HiddenItemCounts()
	if err != nil {
		return err
	}
	fmt.Printf("非表示で未破棄: 提出ファイル・外部参照行 %d 件、コメント %d 件\n", files, comments)
	if *confirm != "PURGE-HIDDEN" {
		return fmt.Errorf("実行していません。物理削除するには -confirm PURGE-HIDDEN が必要です（既存バックアップは消えません）")
	}
	rep, err := st.PurgeHiddenItems()
	if err != nil {
		return err
	}
	fmt.Printf("破棄しました: ファイル行 %d、外部参照行 %d、物理ファイル %d、既に欠落 %d、コメント %d、共有中のため見送り %d、ホールド中のため見送り %d\n",
		rep.FileRowsPurged, rep.ReferenceRowsPurged, rep.PhysicalFilesRemoved, rep.MissingFiles, rep.CommentsPurged, rep.SkippedShared, rep.SkippedHold)
	if rep.SkippedShared > 0 {
		fmt.Println("注意: 表示中の行と実体を共有するグループは削除していません。")
	}
	fmt.Println("注意: 既存のバックアップやスナップショット内の中身は消えていません。")
	return nil
}

// runRebuildSearch rebuilds the derived keyword index from the
// ledger (store.RebuildSearchIndex). Opening the database applies
// any pending migration first, so on a database from before 0025
// this is also what creates the index.
func runRebuildSearch(args []string) error {
	fs := flag.NewFlagSet("rebuild-search", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "使い方: shokai rebuild-search [-db shokai.db]\n\n"+
			"キーワード検索の索引を台帳から作り直します。索引は台帳から導いたものなので、\n"+
			"台帳のデータには触れません。1つのトランザクションで行うため、稼働中のサーバーに\n"+
			"対して実行しても検索は旧い索引か新しい索引のどちらかだけを見ます。\n"+
			"shokai check が索引の行数不一致を報告したときの対処です。\n\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	counts, err := st.RebuildSearchIndex()
	if err != nil {
		return err
	}
	total := 0
	for _, c := range counts {
		fmt.Printf("%s: %d 行\n", c.Table, c.Index)
		total += c.Index
	}
	fmt.Printf("検索索引を作り直しました（%d 表 %d 行）。台帳のデータは変えていません。\n", len(counts), total)
	return nil
}
