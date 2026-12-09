// Command shokai runs the Shokai inquiry-management server.
//
// Usage:
//
//	shokai [serve] [-addr :8080] [-db shokai.db]   start the server (default)
//	shokai seed    [-db shokai.db]                 insert demo data (no-op if data exists)
//
// The server is a single binary; all state lives in one SQLite file,
// so phase-1 deployment is: copy the binary to a machine on the
// office LAN, run it, done.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"shokai/internal/store"
	"shokai/internal/web"
)

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) > 1 && os.Args[1] == "seed" {
		fs := flag.NewFlagSet("seed", flag.ExitOnError)
		dbPath := fs.String("db", "shokai.db", "path to the SQLite database file")
		fs.Parse(os.Args[2:])
		if err := runSeed(*dbPath); err != nil {
			log.Fatalf("seed: %v", err)
		}
		return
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
	seed := fs.Bool("seed", false, "insert demo data if the database is empty")
	fs.Parse(args)
	if err := runServe(*addr, *dbPath, *seed); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

func runSeed(dbPath string) error {
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	inserted, err := st.Seed()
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

func runServe(addr, dbPath string, seed bool) error {
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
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
	log.Printf("Shokai を起動しました: http://localhost%s （DB: %s）", addr, dbPath)
	return http.ListenAndServe(addr, srv.Handler())
}
