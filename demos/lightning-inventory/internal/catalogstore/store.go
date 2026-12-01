// Package catalogstore keeps the catalogue's state in a DynamoDB table: the size the operator
// chose, whether that size is fixed, and how far the load of the catalogue got. The control
// task is the only one that reads or writes it. Without it a replaced control task forgets
// that the catalogue was loaded, and with it the size the workers must agree on.
//
// The state is one item. It is small (a handful of numbers and at most 64 shard numbers), so
// it is written whole, and a write replaces the item.
package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"lightninginv/internal/catalog"
)

// Record is the catalogue's durable state: what a restarted control needs to carry on as if it
// had never stopped.
type Record struct {
	// SKUs and Locations are the size the operator chose.
	SKUs      int
	Locations int
	// SizeLocked says the size can no longer change: keys of it may be in the table.
	SizeLocked bool

	// Active says a load of the catalogue was started, and Epoch is that load's epoch: the last
	// one handed out, so the next load is Epoch+1. Both are zero until a load starts. A producer
	// follows the epoch of the plan it is given, so a restarted control must carry on from this
	// one, not from a number of its own.
	Active bool
	Epoch  int
	// ShardsDone are the shards of that load that were reported done, in ascending order, and
	// Loaded the records they held.
	ShardsDone []int
	Loaded     int64
	// Errors is the load's count of records that were not delivered.
	Errors int64
	// Started is when the load started; the zero time when none did.
	Started time.Time
}

// Validate refuses a record that no control wrote: it would put the demo in a state it cannot
// be in. A restore that finds one stops rather than carrying on from numbers it cannot trust.
func (r Record) Validate() error {
	if err := (catalog.Size{SKUs: r.SKUs, Locations: r.Locations}).Validate(); err != nil {
		return err
	}
	switch {
	case r.Epoch < 0:
		return errors.New("the load epoch is negative")
	case r.Loaded < 0 || r.Errors < 0:
		return errors.New("a count is negative")
	case r.Active != (r.Epoch > 0):
		return errors.New("a load and its epoch go together")
	case !r.Active && (len(r.ShardsDone) > 0 || r.Loaded != 0 || r.Errors != 0):
		return errors.New("a load that never started has progress")
	case r.Active && !r.SizeLocked:
		return errors.New("a load was started and the size is not fixed")
	case len(r.ShardsDone) > catalog.Shards:
		return errors.New("more shards are done than there are")
	}
	seen := map[int]bool{}
	for _, s := range r.ShardsDone {
		if s < 0 || s >= catalog.Shards || seen[s] {
			return fmt.Errorf("shard %d is out of range or listed twice", s)
		}
		seen[s] = true
	}
	return nil
}

// Normalised is the record with its shards in ascending order, which is how it is stored.
func (r Record) Normalised() Record {
	r.ShardsDone = append([]int(nil), r.ShardsDone...)
	sort.Ints(r.ShardsDone)
	return r
}

// ErrNotUsable marks a saved record that no control wrote: it is damaged, or of another layout.
// Reading it again will not help, unlike a store that could not be reached, so a caller that
// retries must not retry this.
var ErrNotUsable = errors.New("the catalogue's saved state is not usable")

// Store keeps one Record.
type Store interface {
	// Load returns the record, or found false when none was ever saved (a demo that has not been
	// asked anything yet). An error is a store that could not be read, or a record that is not
	// valid (ErrNotUsable).
	Load(ctx context.Context) (r Record, found bool, err error)
	// Save replaces the record.
	Save(ctx context.Context, r Record) error
}
