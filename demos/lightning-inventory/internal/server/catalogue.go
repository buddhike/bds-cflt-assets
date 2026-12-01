package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/catalogstore"
)

// catalogueSize is the size of the catalogue the operator chose, and whether it can still change.
// It is the one thing about the catalogue's shape the workers and the console must agree on, so
// control holds it and hands it out: in every plan, and to the console's checks.
type catalogueSize struct {
	size catalog.Size
	// locked is set when keys of this size may be in the table: the load of the catalogue has
	// started, or the live events have run. A smaller catalogue is another population, not a
	// subset of a larger one, and the table keeps the rows it was given, so after this the size
	// cannot change: the demo has to be launched again for another.
	locked bool
	// positions is how many sku and location pairs the catalogue has at this size: the number of
	// records its load sends. It is worked out when the size is chosen, not on every state.
	positions int64
}

// errSizeLocked is the conflict a size change gets once keys of the current size may be in the
// table.
var errSizeLocked = fmt.Errorf("%w: the catalogue size is fixed once the catalogue has started to load or the live events have run, because the table keeps its rows; launch the demo again for another size", ErrConflict)

// errSave is what the browser is told when the catalogue's state could not be kept. What the
// store said is in the log.
var errSave = fmt.Errorf("%w: could not save the catalogue's state; try again", ErrUpstream)

// SizeChange is what the browser may say about the catalogue: how many SKUs and locations
// (stores) it has. Both are required.
type SizeChange struct {
	SKUs      *int `json:"skus"`
	Locations *int `json:"locations"`
}

// Size is the size it names, or an error if either is missing or out of bounds.
func (c SizeChange) Size() (catalog.Size, error) {
	if c.SKUs == nil || c.Locations == nil {
		return catalog.Size{}, fmt.Errorf("%w: give both skus and locations", ErrInvalid)
	}
	z := catalog.Size{SKUs: *c.SKUs, Locations: *c.Locations}
	if err := z.Validate(); err != nil {
		return catalog.Size{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return z, nil
}

// positionsAt is how many positions the catalogue has at size z. 0 when the service has no
// catalogue to count (tests; the console is off for the same reason).
func (s *Service) positionsAt(z catalog.Size) int64 {
	c, err := s.o.Catalog.WithSize(z)
	if err != nil {
		return 0
	}
	return c.Pairs()
}

// MaxSizeChangesPerSec bounds how often the browser may change the size: a token bucket of this
// rate and a burst of sizeChangeBurst. A change counts positions and writes to the store, so it is
// not free; a person choosing a size needs far less.
const (
	MaxSizeChangesPerSec = 2
	sizeChangeBurst      = 5
)

// saveTimeout bounds one write to the store, whatever the store does: a write holds saveMu, and
// everything that changes the catalogue waits behind it.
const saveTimeout = 10 * time.Second

// saveFailuresReset is how long without a failed write ends a run of them: a failure an hour after
// another is a new outage, and is logged as the first of its run.
const saveFailuresReset = time.Minute

// ChangeCatalogueSize chooses the catalogue's size, for the catalogue load and the events that
// follow. It is refused once the size is locked (see catalogueSize), unless it is the size already
// chosen: asking again for what is there changes nothing. The new size is kept in the store before
// it takes effect.
func (s *Service) ChangeCatalogueSize(c SizeChange) error {
	z, err := c.Size()
	if err != nil {
		return err
	}
	// What costs nothing is answered first: the size that is there, and a size that is fixed.
	if done, err := s.sizeAnswered(z); done {
		return err
	}
	if !s.sizeChanges.allow(s.o.Now()) {
		return tooMany(fmt.Sprintf("at most %d size changes per second", MaxSizeChangesPerSec))
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	// Another change may have been made while this one waited its turn.
	if done, err := s.sizeAnswered(z); done {
		return err
	}
	// Counting the positions walks every SKU. Only one change at a time gets here (saveMu).
	positions := s.positionsAt(z)
	s.mu.Lock()
	rec := s.recordLocked()
	s.mu.Unlock()
	rec.SKUs, rec.Locations = z.SKUs, z.Locations
	if err := s.save(rec); err != nil {
		return err
	}
	s.mu.Lock()
	s.cat.size, s.cat.positions = z, positions
	s.mu.Unlock()
	return nil
}

// sizeAnswered says whether a change to size z needs no work: it is the size already in force
// (done, nil) or the size is fixed (done, errSizeLocked).
func (s *Service) sizeAnswered(z catalog.Size) (done bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case z == s.cat.size:
		return true, nil
	case s.cat.locked:
		return true, errSizeLocked
	}
	return false, nil
}

// fixSize fixes the catalogue's size, keeping that in the store before it takes effect. It
// does nothing when the size is fixed already.
func (s *Service) fixSize() error {
	s.mu.Lock()
	locked := s.cat.locked
	s.mu.Unlock()
	if locked {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if s.cat.locked {
		s.mu.Unlock()
		return nil
	}
	rec := s.recordLocked()
	rec.SizeLocked = true
	s.mu.Unlock()
	if err := s.save(rec); err != nil {
		return err
	}
	s.mu.Lock()
	s.cat.locked = true
	s.mu.Unlock()
	return nil
}

// sizedCatalog is the catalogue at the size now chosen, for the console's Select and its check
// of a position.
func (s *Service) sizedCatalog() catalog.Catalog {
	s.mu.Lock()
	z := s.cat.size
	s.mu.Unlock()
	c, err := s.o.Catalog.WithSize(z)
	if err != nil {
		// Only a service built without a catalogue, whose console is off.
		return s.o.Catalog
	}
	return c
}

// recordLocked is the catalogue's state as the store keeps it. The caller holds s.mu.
func (s *Service) recordLocked() catalogstore.Record {
	r := catalogstore.Record{SKUs: s.cat.size.SKUs, Locations: s.cat.size.Locations, SizeLocked: s.cat.locked}
	if s.seed.active {
		r.Active, r.Epoch = true, s.seed.epoch
		for i, sh := range s.seed.shards {
			if sh.done {
				r.ShardsDone = append(r.ShardsDone, i)
			}
		}
		r.Loaded, r.Errors, r.Started = s.seed.loaded, s.seed.errors, s.seed.started
	}
	return r
}

// save keeps r in the store. The caller holds saveMu and not mu. A failure is a fixed message to the
// caller; what the store said is logged, the first time and then every sixtieth failure in a row,
// so a store that is down for minutes is one line a minute, not one a second.
func (s *Service) save(r catalogstore.Record) error {
	if s.o.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
	defer cancel()
	if err := s.o.Store.Save(ctx, r); err != nil {
		now := s.o.Now()
		if now.Sub(s.lastSaveFailure) > saveFailuresReset {
			s.saveFailures = 0
		}
		s.lastSaveFailure = now
		if s.saveFailures++; s.saveFailures == 1 || s.saveFailures%60 == 0 {
			slog.Error("Could not save the catalogue's state", "error", oneLine(err.Error()), "failures_in_a_row", s.saveFailures)
		}
		return errSave
	}
	if s.saveFailures > 0 {
		slog.Info("The catalogue's state is being saved again", "failures_before", s.saveFailures)
		s.saveFailures = 0
	}
	return nil
}

// Restore reads the catalogue's state from the store and takes it as this task's own, so a
// replaced control task carries on where the last one stopped: the same size (and whether it is
// fixed), and the same load, under the same epoch, so the producers that are part-way through it
// are not told to start again. It runs once, before the service takes requests. With nothing
// saved yet it saves the starting state, which also shows at once whether the store can be
// written. An error is a store that cannot be read or written, or a record that is not valid: the
// task must not carry on from state it cannot trust.
func (s *Service) Restore(ctx context.Context) error {
	if s.o.Store == nil {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	rec, found, err := s.o.Store.Load(ctx)
	if err != nil {
		return err
	}
	if found {
		if err := rec.Validate(); err != nil {
			return fmt.Errorf("%w: %v", catalogstore.ErrNotUsable, err)
		}
	}
	if !found {
		s.mu.Lock()
		first := s.recordLocked()
		s.mu.Unlock()
		if err := s.o.Store.Save(ctx, first); err != nil {
			return err
		}
		slog.Info("The catalogue's state was not saved before: starting with the full catalogue")
		return nil
	}
	positions := s.positionsAt(catalog.Size{SKUs: rec.SKUs, Locations: rec.Locations})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cat = catalogueSize{size: catalog.Size{SKUs: rec.SKUs, Locations: rec.Locations}, locked: rec.SizeLocked, positions: positions}
	if rec.Active {
		s.seed.active = true
		s.seed.epoch = rec.Epoch
		s.seed.shards = [catalog.Shards]shard{}
		for _, i := range rec.ShardsDone {
			s.seed.shards[i].done = true
		}
		s.seed.loaded, s.seed.errors, s.seed.started = rec.Loaded, rec.Errors, rec.Started
	}
	slog.Info("Restored the catalogue's state", "skus", rec.SKUs, "locations", rec.Locations, "size_fixed", rec.SizeLocked,
		"load_started", rec.Active, "shards_done", len(rec.ShardsDone))
	return nil
}

// saveEvery is how often the load's progress is kept, when it has changed.
const saveEvery = time.Second

// saveLoop keeps the load's progress in the store, at most once every saveEvery and only when it
// changed, until ctx ends. Heartbeats only mark the progress as changed: the store is never
// called on their path. A write that fails is tried again at the next tick (save logs the failure
// once a minute at most). Progress lost to a stop in between is loaded again by the producers,
// which is harmless: the records of a shard are the same every time.
func (s *Service) saveLoop(ctx context.Context) {
	if s.o.Store == nil {
		return
	}
	t := time.NewTicker(saveEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.flushProgress()
	}
}

// flushProgress keeps the progress if it changed, and reports whether that failed. The state
// shows SaveError while progress that has changed is not in the store, and only then: a change the
// operator asked for that could not be kept was not made, and its answer says so.
func (s *Service) flushProgress() (failed bool) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return false
	}
	rec := s.recordLocked()
	s.dirty = false
	s.mu.Unlock()
	err := s.save(rec)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.dirty = true
		s.saveErr = "the catalogue load's progress could not be saved: a restart of the control task would not remember it"
		return true
	}
	s.saveErr = ""
	return false
}
