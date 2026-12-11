// Command shokai runs the Shokai inquiry-management server.
//
// Usage:
//
//	shokai [serve]       [-addr :8080] [-db shokai.db]
//	                     [-public-url https://…] [-secure-cookies]
//	                     [-log-file shokai.log]  start the server (default)
//	shokai seed          [-db shokai.db] [-demo government|company]
//	                     insert demo data into an empty database (no-op if data
//	                     exists); default government, -demo company for a fictional
//	                     company with a head office, branches and a factory
//	shokai create-admin  -email ID -name 名前 [-password PW] [-db shokai.db]
//	                     create the first administrator (initial password must be changed at first login)
//	shokai reset-password -email ID [-password PW] [-db shokai.db]
//	                     admin reissue of a password (must be changed at next login)
//	shokai backup        -to DIR [-db shokai.db]
//	                     add one timestamped snapshot (database + files) to
//	                     the backup root DIR; safe while the server runs
//	shokai check         [-db shokai.db] [-quick]
//	                     read-only integrity/file/capacity check; exits
//	                     nonzero on problems
//	shokai rebuild-search [-db shokai.db]
//	                     rebuild the derived keyword index from the ledger
//	shokai version       print this binary's version
//	shokai purge-hidden  [-db shokai.db] -confirm PURGE-HIDDEN
//	                     physically remove hidden file bytes/comment bodies
//
// The server is a single binary; all state lives in one SQLite file
// plus the attachments directory beside it, so phase-1 deployment
// is: copy the binary to a machine on the office LAN, run it, done.
// Scheduling backups and checks is cron's or Task Scheduler's job,
// not built in.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"shokai/internal/auth"
	"shokai/internal/model"
	"shokai/internal/store"
	"shokai/internal/version"
	"shokai/internal/web"
)

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "seed":
			fs := flag.NewFlagSet("seed", flag.ExitOnError)
			dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
			demo := fs.String("demo", store.DemoGovernment, "demo to insert: government or company")
			fs.Parse(os.Args[2:])
			if fs.NArg() > 0 {
				log.Fatalf("不明な引数です: %s", strings.Join(fs.Args(), " "))
			}
			if err := runSeed(*dbPath, *demo); err != nil {
				log.Fatalf("seed: %v", err)
			}
			return
		case "create-admin":
			if err := runCreateAdmin(os.Args[2:]); err != nil {
				log.Fatalf("create-admin: %v", err)
			}
			return
		case "reset-password":
			if err := runResetPassword(os.Args[2:]); err != nil {
				log.Fatalf("reset-password: %v", err)
			}
			return
		case "backup", "check", "version", "purge-hidden", "rebuild-search":
			// Operations commands (ops.go).
			run := map[string]func([]string) error{
				"backup": runBackup, "check": runCheck, "version": runVersion, "purge-hidden": runPurgeHidden,
				"rebuild-search": runRebuildSearch,
			}[os.Args[1]]
			if err := run(os.Args[2:]); err != nil {
				log.Fatalf("%s: %v", os.Args[1], err)
			}
			return
		case "help", "-h", "--help", "-help":
			if len(os.Args) > 2 {
				log.Fatalf("不明な引数です: %s", strings.Join(os.Args[2:], " "))
			}
			fmt.Print(usageText)
			return
		default:
			// A bare word that is not a command is a typo, not a
			// request to start the server with it ignored.
			if !strings.HasPrefix(os.Args[1], "-") && os.Args[1] != "serve" {
				fmt.Fprintf(os.Stderr, "不明なコマンドです: %s\n\n%s", os.Args[1], usageText)
				os.Exit(2)
			}
		}
	}

	// Default subcommand: serve. Allow flags with or without the
	// explicit "serve" argument.
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	seed := fs.Bool("seed", false, "insert the government demo if the database is empty (for the company demo, run `shokai seed -demo company` first)")
	publicURL := fs.String("public-url", "", "利用者が実際に開くオリジン（例 https://shokai.example.jp）。パスは含められません。案内文のURLに使い、httpsならSecureクッキーとHSTSを有効にします")
	secureCookies := fs.Bool("secure-cookies", false, "Secureクッキーを強制する（TLS終端プロキシの背後で -public-url を使わない場合）")
	logFile := fs.String("log-file", "", "JSONアクセスログの追記先（未指定なら標準エラー）。ローテーションはOS側の仕事です")
	fs.Parse(args)
	if fs.NArg() > 0 {
		log.Fatalf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	if err := runServe(*addr, *dbPath, *seed, *publicURL, *secureCookies, *logFile); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

// usageText is `shokai help`. Each command's -h has its flags.
const usageText = `使い方: shokai <コマンド> [フラグ]

  serve           サーバーを起動する（省略時の既定）  [-addr :8080] [-db shokai.db] [-seed]
                  [-public-url https://…] [-secure-cookies] [-log-file <ファイル>]
  seed            空のデータベースにデモデータを入れる  [-db shokai.db] [-demo government|company]
  create-admin    管理者を作成する  -email ID -name 名前 [-db shokai.db]
  reset-password  パスワードを再発行する  -email ID [-db shokai.db]
  backup          バックアップのスナップショットを1つ追加する  -to <バックアップ先> [-db shokai.db]
  check           データベースとファイルを読み取り専用で検査する  [-db shokai.db] [-quick]
  rebuild-search  キーワード検索の索引を台帳から作り直する  [-db shokai.db]
  version         このバイナリのバージョンを表示する
  purge-hidden    非表示にした中身を確認付きで物理削除する  [-db shokai.db] -confirm PURGE-HIDDEN
  help            この一覧を表示する

各コマンドの詳しい使い方は shokai <コマンド> -h で見られます。
`

func runSeed(dbPath, demo string) error {
	// Reject a mistyped demo before Open creates a database file.
	if demo != store.DemoGovernment && demo != store.DemoCompany {
		return fmt.Errorf("不明なデモです: %q（government または company を指定してください）", demo)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	inserted, err := st.SeedDemo(demo)
	if err != nil {
		return err
	}
	if inserted {
		fmt.Println("デモデータを投入しました。")
	} else {
		fmt.Println("既にデータが存在するため、シードはスキップしました。")
	}
	return nil
}

// printInitialPasswordExpiry says by when a just-issued password has
// to be used, reading the expiry back from the store so what is
// printed is what is enforced. Japanese wall time, as the screens
// show it, whatever timezone the server itself is set to. A failed
// read-back prints nothing: the password above it is the thing that
// cannot be shown again.
func printInitialPasswordExpiry(st *store.Store, userID int64) {
	u, err := st.GetUserAuth(userID)
	if err != nil || u.InitialPasswordExpiresAt.IsZero() {
		return
	}
	jst := time.FixedZone("JST", 9*60*60)
	fmt.Printf("初期パスワードの有効期限: %s（日本時間）\n",
		u.InitialPasswordExpiresAt.In(jst).Format("2006-01-02 15:04"))
}

// runCreateAdmin creates an administrator account. The password is
// an initial password: the user must change it at first login
// (architecture doc §3.1), and it expires store.InitialPasswordTTL
// after issue whether it was generated or given with -password. If
// -password is omitted, one is generated and printed once.
func runCreateAdmin(args []string) error {
	fs := flag.NewFlagSet("create-admin", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	email := fs.String("email", "", "login ID (email address)")
	name := fs.String("name", "", "display name")
	password := fs.String("password", "", "initial password (generated if omitted)")
	orgName := fs.String("org-name", "", "create a new organization with this name (default: use the first existing organization)")
	orgCode := fs.String("org-code", "", "code for the new organization")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	if *email == "" || *name == "" {
		return fmt.Errorf("-email と -name は必須です")
	}
	pw := *password
	generated := false
	if pw == "" {
		var err error
		pw, err = store.GenerateInitialPassword()
		if err != nil {
			return err
		}
		generated = true
	}
	if err := auth.ValidatePassword(pw, *email, ""); err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	var orgID int64
	if *orgName != "" {
		code := *orgCode
		if code == "" {
			code = "org-" + strings.Split(*email, "@")[0]
		}
		orgID, err = st.CreateOrganization(*orgName, code)
		if err != nil {
			return err
		}
	} else {
		orgs, err := st.ListOrganizations()
		if err != nil {
			return err
		}
		for _, o := range orgs {
			if o.Kind == model.OrgKindInternal && o.Active {
				orgID = o.ID
				break
			}
		}
		if orgID == 0 {
			orgID, err = st.CreateOrganization("自組織", "self")
			if err != nil {
				return err
			}
		}
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	id, err := st.CreateUser(orgID, *name, *email, model.RoleAdmin, hash, true)
	if err != nil {
		return err
	}
	_ = st.Audit(0, "auth.user_create", "user", id,
		fmt.Sprintf("管理者アカウントを作成（%s）", *email))
	fmt.Printf("管理者を作成しました: %s（%s）\n", *name, *email)
	if generated {
		fmt.Printf("初期パスワード: %s\n", pw)
	}
	printInitialPasswordExpiry(st, id)
	fmt.Println("初回ログイン時にパスワードの変更が求められます。")
	return nil
}

// runResetPassword is the admin reissue path (architecture doc
// §5.2: no self-service reset in phase 1). The new password must be
// changed at next login, expires store.InitialPasswordTTL after issue
// whether it was generated or given with -password, and existing
// sessions are invalidated. The login limiter is in-memory state of
// the running server, so this command cannot clear a lock the way the
// admin screen's reissue does; the output says so.
func runResetPassword(args []string) error {
	fs := flag.NewFlagSet("reset-password", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	email := fs.String("email", "", "login ID (email address) of the account")
	password := fs.String("password", "", "new initial password (generated if omitted)")
	fs.Parse(args)
	if fs.NArg() > 0 {
		return fmt.Errorf("不明な引数です: %s", strings.Join(fs.Args(), " "))
	}
	if *email == "" {
		return fmt.Errorf("-email は必須です")
	}
	pw := *password
	generated := false
	if pw == "" {
		var err error
		pw, err = store.GenerateInitialPassword()
		if err != nil {
			return err
		}
		generated = true
	}
	if err := auth.ValidatePassword(pw, *email, ""); err != nil {
		return err
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	user, err := st.GetUserByLoginID(*email)
	if err != nil {
		return fmt.Errorf("ユーザーが見つかりません: %s", *email)
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	if err := st.SetPasswordHash(user.ID, hash, true); err != nil {
		return err
	}
	if err := st.DeleteSessionsForUser(user.ID, ""); err != nil {
		return fmt.Errorf("セッション無効化に失敗: %w", err)
	}
	if err := st.Audit(0, "auth.password_reset", "user", user.ID, fmt.Sprintf("パスワードを再発行（%s）", *email)); err != nil {
		return err
	}
	fmt.Printf("パスワードを再発行しました: %s\n", *email)
	if generated {
		fmt.Printf("初期パスワード: %s\n", pw)
	}
	printInitialPasswordExpiry(st, user.ID)
	fmt.Println("次回ログイン時にパスワードの変更が求められます。")
	fmt.Println("試行が続いて一時的にロックされている場合は、最大10分待つか、管理画面でロックを解除してください。")
	return nil
}

func runServe(addr, dbPath string, seed bool, publicURL string, secureCookies bool, logFile string) error {
	if os.Getenv("SHOKAI_DEV_AUTH") == "1" {
		host, _, _ := net.SplitHostPort(addr)
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("SHOKAI_DEV_AUTH=1 はループバック以外では使えません")
		}
		log.Println("警告: SHOKAI_DEV_AUTH=1（認証なし開発モード）")
	}
	// The deployment facts are validated before the database is
	// opened: a broken combination (Secure cookies under an http
	// public URL, a path prefix the routes cannot serve) is a
	// startup error with nothing touched. Proxy headers are never
	// trusted in their place (internal/web/deployment.go).
	deployment, err := web.ParseDeployment(publicURL, secureCookies)
	if err != nil {
		return err
	}
	deployment.LogWriter = os.Stderr
	if logFile != "" {
		// Append, owner-only: the log holds addresses and user IDs.
		// The directory must exist; rotation belongs to the OS
		// (logrotate, or the service wrapper), not the binary.
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("-log-file を開けません: %w", err)
		}
		defer f.Close()
		deployment.LogWriter = f
	}
	for _, warning := range deployment.Warnings(addr) {
		log.Println(warning)
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if n, err := st.CountUsers(); err == nil && n == 0 {
		log.Println("ユーザーが登録されていません。`shokai create-admin -email <ID> -name <名前>` で初期管理者を作成してください（デモ用には -seed も使えます）")
	}
	if seed {
		inserted, err := st.Seed()
		if err != nil {
			return fmt.Errorf("seed: %w", err)
		}
		if inserted {
			log.Println("デモデータを投入しました")
		}
	}
	if st.HasDemoUsers() {
		log.Println("警告: 既知のデモ用認証情報を持つ可能性のあるデモ利用者がいます。本番データには使わないでください")
	}
	srv, err := web.NewWithDeployment(st, deployment)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: srv.Handler(),
		// Slow headers and idle keep-alives are cut quickly. The
		// whole-request and response deadlines are generous on
		// purpose: a 202 MiB upload or a case ZIP on a slow office
		// link is legitimate work, and the body limits
		// (internal/web/middleware.go) already bound how much a
		// request can hold. A proxy in front may set tighter ones.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Hour,
		WriteTimeout:      time.Hour,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
	public := ""
	if deployment.PublicURL != "" {
		public = "、公開URL: " + deployment.PublicURL
	}
	log.Printf("Shokai %s を起動しました: %s で待ち受け（DB: %s%s）", version.String(), listener.Addr(), dbPath, public)

	// SIGINT/SIGTERM drain in-flight requests instead of cutting an
	// upload in half. A service wrapper that simply kills the
	// process still gets the old behaviour; SQLite and the
	// write-then-register file handling tolerate it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()
	select {
	case err := <-errs:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		log.Println("停止信号を受けました。処理中のリクエストを待って終了します")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("30秒で処理が終わらなかったため強制終了しました: %w", err)
		}
		return nil
	}
}
