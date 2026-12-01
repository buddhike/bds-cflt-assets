package server

import (
	"fmt"

	"lightninginv/internal/catalog"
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

// ChangeCatalogueSize chooses the catalogue's size, for the catalogue load and the events that
// follow. It is refused once the size is locked (see catalogueSize), unless it is the size already
// chosen: asking again for what is there changes nothing.
func (s *Service) ChangeCatalogueSize(c SizeChange) error {
	z, err := c.Size()
	if err != nil {
		return err
	}
	// Counting the positions walks every SKU: not under the lock.
	positions := s.positionsAt(z)
	s.mu.Lock()
	defer s.mu.Unlock()
	if z == s.cat.size {
		return nil
	}
	if s.cat.locked {
		return errSizeLocked
	}
	s.cat.size, s.cat.positions = z, positions
	return nil
}

// lockSizeLocked fixes the catalogue's size. The caller holds s.mu.
func (s *Service) lockSizeLocked() { s.cat.locked = true }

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
