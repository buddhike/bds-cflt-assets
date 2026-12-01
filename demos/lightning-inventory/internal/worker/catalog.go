package worker

import (
	"log/slog"

	"lightninginv/internal/catalog"
	"lightninginv/internal/protocol"
)

// planCatalog is the catalogue a plan describes: base's density at the plan's size. A plan with
// no size is the full-size catalogue, the one a control that predates sizes meant.
func planCatalog(base catalog.Catalog, pl protocol.Plan) (catalog.Catalog, error) {
	size := catalog.Size{SKUs: pl.SKUs, Locations: pl.Locations}
	if size == (catalog.Size{}) {
		size = catalog.FullSize
	}
	return base.WithSize(size)
}

// sampling keeps one Sampler for the catalogue the current plan describes, and makes another
// when the plan's size changes. It is not safe for concurrent use: the pacer's goroutine owns it.
type sampling struct {
	base      catalog.Catalog // the configured density, at the full size
	missRatio float64
	seed      uint64

	cur catalog.Catalog
	s   *catalog.Sampler
	bad catalog.Size // the last size that was refused, so it is logged once
}

// sampler returns the Sampler for pl's catalogue. A size that is not valid (control never sends
// one) is logged once and the last good catalogue stays in use.
func (f *sampling) sampler(pl protocol.Plan) *catalog.Sampler {
	c, err := planCatalog(f.base, pl)
	if err != nil {
		if size := (catalog.Size{SKUs: pl.SKUs, Locations: pl.Locations}); size != f.bad {
			f.bad = size
			slog.Warn("The plan's catalogue size is not valid; keeping the last one", "skus", pl.SKUs, "locations", pl.Locations, "error", err)
		}
		if f.s != nil {
			return f.s
		}
		c = f.base
	}
	if f.s == nil || c != f.cur {
		if f.s != nil {
			slog.Info("The catalogue size changed", "skus", c.Size().SKUs, "locations", c.Size().Locations)
		}
		f.cur, f.s = c, catalog.NewSampler(c, f.missRatio, f.seed)
	}
	return f.s
}
