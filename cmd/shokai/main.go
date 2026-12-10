// Command shokai runs the Shokai inquiry-management server.
//
// Usage:
//
//	shokai [serve]       [-addr :8080] [-db shokai.db]  start the server (default)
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
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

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
		case "backup", "check", "version", "purge-hidden":
			// Operations commands (ops.go).
			run := map[string]func([]string) error{
				"backup": runBackup, "check": runCheck, "version": runVersion, "purge-hidden": runPurgeHidden,
			}[os.Args[1]]
			if err := run(os.Args[2:]); err != nil {
				log.Fatalf("%s: %v", os.Args[1], err)
			}
			return
		case "help", "-h", "--help", "-help":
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
	fs.Parse(args)
	if err := runServe(*addr, *dbPath, *seed); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

// usageText is `shokai help`. Each command's -h has its flags.
const usageText = `使い方: shokai <コマンド> [フラグ]

  serve           サーバーを起動する（省略時の既定）  [-addr :8080] [-db shokai.db] [-seed]
  seed            空のデータベースにデモデータを入れる  [-db shokai.db] [-demo government|company]
  create-admin    管理者を作成する  -email ID -name 名前 [-db shokai.db]
  reset-password  パスワードを再発行する  -email ID [-db shokai.db]
  backup          バックアップのスナップショットを1つ追加する  -to <バックアップ先> [-db shokai.db]
  check           データベースとファイルを読み取り専用で検査する  [-db shokai.db] [-quick]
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

// generatePassword returns a random 20-character password.
func generatePassword() (string, error) {
	tok, err := store.RandomToken()
	if err != nil {
		return "", err
	}
	return tok[:20], nil
}

// runCreateAdmin creates an administrator account. The password is
// an initial password: the user must change it at first login
// (architecture doc §3.1). If -password is omitted, one is generated
// and printed once.
func runCreateAdmin(args []string) error {
	fs := flag.NewFlagSet("create-admin", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	email := fs.String("email", "", "login ID (email address)")
	name := fs.String("name", "", "display name")
	password := fs.String("password", "", "initial password (generated if omitted)")
	orgName := fs.String("org-name", "", "create a new organization with this name (default: use the first existing organization)")
	orgCode := fs.String("org-code", "", "code for the new organization")
	fs.Parse(args)
	if *email == "" || *name == "" {
		return fmt.Errorf("-email と -name は必須です")
	}
	pw := *password
	generated := false
	if pw == "" {
		var err error
		pw, err = generatePassword()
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
	fmt.Println("初回ログイン時にパスワードの変更が求められます。")
	return nil
}

// runResetPassword is the admin reissue path (architecture doc
// §5.2: no self-service reset in phase 1). The new password must be
// changed at next login, and existing sessions are invalidated.
func runResetPassword(args []string) error {
	fs := flag.NewFlagSet("reset-password", flag.ExitOnError)
	dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
	email := fs.String("email", "", "login ID (email address) of the account")
	password := fs.String("password", "", "new initial password (generated if omitted)")
	fs.Parse(args)
	if *email == "" {
		return fmt.Errorf("-email は必須です")
	}
	pw := *password
	generated := false
	if pw == "" {
		var err error
		pw, err = generatePassword()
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
	_ = st.DeleteSessionsForUser(user.ID, "")
	_ = st.Audit(0, "auth.password_reset", "user", user.ID,
		fmt.Sprintf("パスワードを再発行（%s）", *email))
	fmt.Printf("パスワードを再発行しました: %s\n", *email)
	if generated {
		fmt.Printf("初期パスワード: %s\n", pw)
	}
	fmt.Println("次回ログイン時にパスワードの変更が求められます。")
	return nil
}

func runServe(addr, dbPath string, seed bool) error {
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
	srv, err := web.New(st)
	if err != nil {
		return err
	}
	log.Printf("Shokai %s を起動しました: http://localhost%s （DB: %s）", version.String(), addr, dbPath)
	return http.ListenAndServe(addr, srv.Handler())
}
