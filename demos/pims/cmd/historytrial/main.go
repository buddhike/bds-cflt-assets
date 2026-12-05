// Command historytrial loads the Initialise step's history into a local MySQL or MariaDB and
// reports how long it took. It exists to measure the load without a Confluent Cloud account:
// the rows are written exactly as the server writes them, but nothing here reads them back
// through Debezium or Tableflow, so the time it prints is the database's, a lower bound on a
// real load. It is a developer's tool, not part of the demo, and writes to whatever database it
// is pointed at, so point it at a throwaway one.
//
//	go run ./cmd/historytrial -password rootpw -port 33307 -fresh
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"pims/internal/history"
	"pims/internal/schema"
)

func main() {
	host := flag.String("host", "127.0.0.1", "MySQL host")
	port := flag.Int("port", 33306, "MySQL port")
	user := flag.String("user", "root", "MySQL user")
	password := flag.String("password", "", "MySQL password")
	seed := flag.Uint64("seed", 1, "seed of the history")
	fresh := flag.Bool("fresh", false, "empty the four tables first")
	years := flag.Int("years", 0, "years of history (default: all five)")
	patients := flag.Int("patients", 0, "total patients (default: the planned scale)")
	flag.Parse()

	if err := run(*host, *port, *user, *password, *seed, *fresh, *years, *patients); err != nil {
		fmt.Fprintln(os.Stderr, "historytrial:", err)
		os.Exit(1)
	}
}

func run(host string, port int, user, password string, seed uint64, fresh bool, years, patients int) error {
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	db, err := schema.Open(ctx, schema.Conn{Host: host, Port: port, User: user, Password: password}, log)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := schema.Install(ctx, db, "trial-debezium-password", log); err != nil {
		return err
	}
	if fresh {
		if _, err := db.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
			return err
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
			return err
		}
		for _, t := range []string{"visits", "appointments", "patients", "practices"} {
			if _, err := conn.ExecContext(ctx, "TRUNCATE TABLE "+t); err != nil {
				return err
			}
		}
	}

	sink := history.NewMySQL(db)
	today := time.Now().UTC()
	cfg := history.Config{Seed: seed, SimStart: today, Years: years, TotalPatients: patients}
	start := time.Now()
	var last time.Time
	pl, err := history.Run(ctx, history.Options{
		Config: cfg, Sink: sink,
		OnProgress: func(p history.Progress) {
			if time.Since(last) < 5*time.Second && p.Rows != p.Total {
				return
			}
			last = time.Now()
			fmt.Printf("%-8s %9d / %d rows, month %d of %d, %s\n", p.Phase, p.Rows, p.Total, p.Month, p.Months, time.Since(start).Round(time.Second))
		},
	})
	if err != nil {
		return err
	}
	elapsed := time.Since(start)
	fmt.Printf("\nwrote %d rows (%d patients, %d appointments, %d visits) from %s to %s\n",
		pl.Total, pl.Patients, pl.Appointments, pl.Visits, pl.First.Format(time.DateOnly), pl.Last.Format(time.DateOnly))
	fmt.Printf("took %s: %.0f rows/s\n", elapsed.Round(time.Millisecond), float64(pl.Total)/elapsed.Seconds())
	return nil
}
