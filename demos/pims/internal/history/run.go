package history

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// BatchRows is how many rows go in one statement, and how often a load can report progress or
// notice that it was stopped.
const BatchRows = 1000

// Phases a load reports.
const (
	PhasePlanning = "planning"
	PhaseLoading  = "loading"
)

// Progress is where a load is.
type Progress struct {
	Phase string
	// Rows written so far, including those a resumed load found already written, of Total.
	Rows, Total int64
	// Month is how many months are written, of Months.
	Month, Months int
}

// Plan is how much a Config writes.
type Plan struct {
	// MonthRows are the rows of each month, which a resumed load needs to know where it is.
	MonthRows                      []int64
	Total                          int64
	Patients, Appointments, Visits int64
	BadDays                        []BadDay
	First, Last                    time.Time
}

// Count generates the whole history without writing it and says how much there is. It takes
// about a second at the default scale.
func Count(cfg Config) (Plan, error) {
	g, err := New(cfg)
	if err != nil {
		return Plan{}, err
	}
	pl := Plan{BadDays: g.BadDays(), First: g.First(), Last: g.Last()}
	for {
		m, ok := g.Next(false)
		if !ok {
			return pl, nil
		}
		pl.MonthRows = append(pl.MonthRows, int64(m.Rows()))
		pl.Total += int64(m.Rows())
		pl.Patients += int64(len(m.Patients))
		pl.Appointments += int64(len(m.Appointments))
		pl.Visits += int64(len(m.Visits))
	}
}

// ErrShortfall is the error of a load that finished writing and found fewer rows in the tables
// than the plan has. INSERT IGNORE skips a row without saying so, so the end of a load counts.
var ErrShortfall = errors.New("the history is short of rows")

// Options say how Run goes about a load.
type Options struct {
	Config Config
	Sink   Sink
	// DoneMonths is how many months an earlier run finished. Run writes from the next one.
	DoneMonths int
	// OnProgress is called as a load goes. It must not block.
	OnProgress func(Progress)
	// OnMonth is called after each month is written, with how many are. A load that stops
	// resumes after the last one it reported, so a failure here ends the load.
	OnMonth func(ctx context.Context, doneMonths int, rows int64) error
}

// Run writes the history. It stops, with the context's error, as soon as the context ends,
// between two statements. Months already written (DoneMonths) are generated again and skipped:
// the generator is deterministic and quick, and that is what keeps their ids and the rest.
func Run(ctx context.Context, o Options) (Plan, error) {
	report := func(p Progress) {
		if o.OnProgress != nil {
			o.OnProgress(p)
		}
	}
	report(Progress{Phase: PhasePlanning})
	pl, err := Count(o.Config)
	if err != nil {
		return Plan{}, err
	}
	months := len(pl.MonthRows)
	if o.DoneMonths < 0 || o.DoneMonths > months {
		return pl, fmt.Errorf("%d months are recorded as written, of %d", o.DoneMonths, months)
	}
	var rows int64
	for _, n := range pl.MonthRows[:o.DoneMonths] {
		rows += n
	}
	report(Progress{Phase: PhaseLoading, Rows: rows, Total: pl.Total, Month: o.DoneMonths, Months: months})
	if err := ctx.Err(); err != nil {
		return pl, err
	}
	if err := o.Sink.EnsurePractices(ctx); err != nil {
		return pl, err
	}
	// After the practices and before any row: from here on a row written by someone else cannot take
	// an id the history will use. The statement sets each counter to the number asked for, or to the
	// table's highest id plus one if that is higher (MySQL 8.x compares with the rows, not with the live
	// counter). It is safe because the history's ids sit above everything else in the tables. A resumed
	// load does it again, and the counters end where they were, or higher if rows came since.
	if err := o.Sink.ReserveIDs(ctx, PatientIDBase+pl.Patients+1, AppointmentIDBase+pl.Appointments+1, VisitIDBase+pl.Visits+1); err != nil {
		return pl, err
	}
	g, err := New(o.Config)
	if err != nil {
		return pl, err
	}
	for i := range months {
		if err := ctx.Err(); err != nil {
			return pl, err
		}
		skip := i < o.DoneMonths
		m, _ := g.Next(!skip)
		if skip {
			continue
		}
		step := func(n int, write func(from, to int) error) error {
			for from := 0; from < n; from += BatchRows {
				if err := ctx.Err(); err != nil {
					return err
				}
				to := min(from+BatchRows, n)
				if err := write(from, to); err != nil {
					return err
				}
				rows += int64(to - from)
				report(Progress{Phase: PhaseLoading, Rows: rows, Total: pl.Total, Month: i, Months: months})
			}
			return nil
		}
		if err := step(len(m.Patients), func(a, b int) error { return o.Sink.WritePatients(ctx, m.Patients[a:b]) }); err != nil {
			return pl, err
		}
		if err := step(len(m.Appointments), func(a, b int) error { return o.Sink.WriteAppointments(ctx, m.Appointments[a:b]) }); err != nil {
			return pl, err
		}
		if err := step(len(m.Visits), func(a, b int) error { return o.Sink.WriteVisits(ctx, m.Visits[a:b]) }); err != nil {
			return pl, err
		}
		if o.OnMonth != nil {
			if err := o.OnMonth(ctx, i+1, rows); err != nil {
				return pl, err
			}
		}
		report(Progress{Phase: PhaseLoading, Rows: rows, Total: pl.Total, Month: i + 1, Months: months})
	}
	// Nothing says a row was skipped, so count: a load, a resumed one too, ends only when every table
	// holds every row of the plan. (A month in flight at a stop is written again whole, so a resume
	// is held to the same total as a first run.)
	got, err := o.Sink.CountRows(ctx, pl.Patients, pl.Appointments, pl.Visits)
	if err != nil {
		return pl, err
	}
	want := RowCounts{pl.Patients, pl.Appointments, pl.Visits}
	if got != want {
		return pl, fmt.Errorf("%w: patients %d of %d, appointments %d of %d, visits %d of %d", ErrShortfall,
			got.Patients, want.Patients, got.Appointments, want.Appointments, got.Visits, want.Visits)
	}
	return pl, nil
}
