package sim

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// SeedResult says what Seed wrote.
type SeedResult struct {
	// Practices is how many practices Seed added: the one its first patient registers at,
	// when the table was empty, and none otherwise.
	Practices    int
	Patients     int
	Appointments int
	Visits       int
}

// Total is how many records Seed wrote.
func (r SeedResult) Total() int { return r.Practices + r.Patients + r.Appointments + r.Visits }

// Seed writes one record to each table that has none: a patient, an appointment and a
// visit, and the practice the patient belongs to when there is none (the table is not
// otherwise filled until a simulation starts). Debezium registers a topic's schema with the topic's first record, and Tableflow
// cannot be enabled before the schemas exist. Seed is that first record and nothing more.
//
// It is not a simulation: it uses the generator and the model so the records are as
// realistic as the simulator's, and it counts nothing in Stats. It is safe to repeat, since
// a table that has a record is left alone. While it runs a Start is refused, because the
// generator belongs to one writer at a time.
func (s *Simulator) Seed(ctx context.Context) (SeedResult, error) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return SeedResult{}, ErrAlreadyRunning
	}
	s.started = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
	}()

	m := newModel(time.Now().UTC())
	lctx, cancel := context.WithTimeout(ctx, s.loadTO)
	snap, err := s.store.Load(lctx, m.now)
	cancel()
	if err != nil {
		return SeedResult{}, fmt.Errorf("load the clinic: %w", err)
	}
	m.restore(snap)
	s.mu.Lock()
	s.practicesAdded = 0
	s.mu.Unlock()

	var res SeedResult
	// The tables with something in them are told by what Load reads: every patient, every
	// appointment from today on or awaiting a visit, and the time of the latest visit.
	if len(snap.Patients) == 0 {
		// Register at a practice that exists, so the seed adds none beside the first.
		practice := DefaultPracticeID
		if len(snap.Practices) > 0 {
			practice = snap.Practices[0]
		}
		register := func(ctx context.Context, m *model) error { return s.registerAt(ctx, m, practice) }
		if err := s.once(ctx, m, register, func() bool { return len(m.patients) > 0 }); err != nil {
			return res, fmt.Errorf("seed a patient: %w", err)
		}
		res.Patients = 1
	}
	if len(snap.Booked) == 0 && len(snap.Scheduled) == 0 {
		if err := s.once(ctx, m, s.bookAppointment, func() bool { return len(m.scheduled) > 0 }); err != nil {
			return res, fmt.Errorf("seed an appointment: %w", err)
		}
		res.Appointments = 1
	}
	if snap.Latest.IsZero() && len(snap.OpenVisits) == 0 {
		if err := s.once(ctx, m, s.walkIn, func() bool { return len(m.open) > 0 }); err != nil {
			return res, fmt.Errorf("seed a visit: %w", err)
		}
		res.Visits = 1
	}
	s.mu.Lock()
	res.Practices = s.practicesAdded
	s.mu.Unlock()
	s.log.Info("Seeded the tables", "practices", res.Practices, "patients", res.Patients, "appointments", res.Appointments, "visits", res.Visits)
	return res, nil
}

// seedAttempts is how many times Seed tries an event before it gives up.
const seedAttempts = 5

// errNothingWritten means an event found nothing it could do, which the simulator shrugs
// off by trying again on its next tick. Seed has no next tick, so it tries a few times.
var errNothingWritten = errors.New("no record could be written")

// once runs an event until done reports that it wrote its record. Each try has the time limit
// of one simulated event, so a database that stops answering ends the step with an error and
// does not hang it. A draw that finds no free slot or idle patient, and a race lost to someone
// else's write (a console booking the same slot, say), which the simulator treats as a lost race
// and moves on from, are tried again, up to seedAttempts times. Any other error ends it.
func (s *Simulator) once(ctx context.Context, m *model, event func(context.Context, *model) error, done func() bool) error {
	var lost error
	for range seedAttempts {
		ectx, cancel := context.WithTimeout(ctx, s.opTO)
		err := event(ectx, m)
		cancel()
		switch {
		case err == nil:
			if done() {
				return nil
			}
		case errors.Is(err, ErrConflict):
			lost = err
		default:
			return err
		}
	}
	if lost != nil {
		return lost
	}
	return errNothingWritten
}
