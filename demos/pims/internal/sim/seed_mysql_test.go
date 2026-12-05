package sim

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"pims/internal/schema"
)

// TestSeedAgainstMySQL seeds an empty copy of the PIMS schema, with its keys and checks,
// and then seeds it again. The other integration tests share one database and leave rows
// in it, so this one makes a database of its own and drops it. Set
// PIMS_TEST_MYSQL_ROOT_PASSWORD (and PIMS_TEST_MYSQL_PORT) to run.
func TestSeedAgainstMySQL(t *testing.T) {
	pw := os.Getenv("PIMS_TEST_MYSQL_ROOT_PASSWORD")
	if pw == "" {
		t.Skip("set PIMS_TEST_MYSQL_ROOT_PASSWORD to run")
	}
	port := 33306
	if p := os.Getenv("PIMS_TEST_MYSQL_PORT"); p != "" {
		var err error
		if port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("PIMS_TEST_MYSQL_PORT=%q is not a port", p)
		}
	}
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	root, err := schema.Open(ctx, schema.Conn{Host: "127.0.0.1", Port: port, User: "root", Password: pw}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })

	name := fmt.Sprintf("pims_seed_%d", time.Now().UnixNano()%1e9)
	if _, err := root.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = root.ExecContext(ctx, "DROP DATABASE "+name) })

	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = "root", pw, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), name
	cfg.ParseTime, cfg.Loc = true, time.UTC
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range schema.Statements() {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("install schema: %v", err)
		}
	}

	count := func() [4]int {
		var n [4]int
		for i, tbl := range schema.Tables {
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n[i]); err != nil {
				t.Fatal(err)
			}
		}
		return n
	}

	// Many seeds, since the draw of provider, slot and visit type is random: every one must
	// satisfy the schema's keys and checks.
	for i := range 25 {
		if _, err := db.ExecContext(ctx, "DELETE FROM visits"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM appointments"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM patients"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM practices"); err != nil {
			t.Fatal(err)
		}
		s := New(NewMySQLStore(db), log, uint64(i+1))
		res, err := s.Seed(ctx)
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		if res != (SeedResult{Practices: 1, Patients: 1, Appointments: 1, Visits: 1}) || count() != [4]int{1, 1, 1, 1} {
			t.Fatalf("seed %d: result %+v, rows %v", i, res, count())
		}
		again, err := s.Seed(ctx)
		if err != nil || again.Total() != 0 || count() != [4]int{1, 1, 1, 1} {
			t.Fatalf("seed %d, repeated: result %+v (%v), rows %v", i, again, err, count())
		}
	}

	// The simulator carries on from the seeded clinic.
	s := New(NewMySQLStore(db), log, 99)
	if err := s.Start(ctx, MaxRate); err != nil {
		t.Fatalf("Start after a seed: %v", err)
	}
	time.Sleep(time.Second)
	s.Stop()
	if st := s.Stats(); st.Errors != 0 || st.Events == 0 {
		t.Errorf("after a seed: %d events, %d errors (%s)", st.Events, st.Errors, st.LastError)
	}
}
