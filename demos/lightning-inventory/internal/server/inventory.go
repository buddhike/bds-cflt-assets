package server

// The inventory console: read-after-write of one position, from the browser.
//
//	Select  a random position the catalogue stocks (no table, no Kafka).
//	Query   the position's quantity, by primary key, from the Lightning Table.
//	Sell    read the quantity, write it minus one to the topic, wait for the ack.
//	Stock   the same with plus one.
//
// The user then queries again to see the table catch up with the write: that gap is what the
// demo shows. Nothing here claims the table already shows a write, because the table is
// updated from the topic and the write is only acknowledged by Kafka.
//
// The server holds the authority. The browser sends a sku and a location, and for Sell and
// Stock the word "sell" or "stock": never a quantity, a delta, a topic or an endpoint. A pair
// that the catalogue does not stock is refused with 400 before any SQL or record is built.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"lightninginv/internal/catalog"
	"lightninginv/internal/lightning"
	"lightninginv/internal/worker"
)

// Bounds of the console, which the browser cannot change: the cluster is billed.
const (
	// MaxAdjustmentsPerSec bounds Sell and Stock together, with a burst of as many.
	MaxAdjustmentsPerSec = 5
	// MaxLookupsPerSec bounds Query and Select together, with a burst of as many. (Sell and Stock
	// look the position up as well, and count against their own bound only.)
	MaxLookupsPerSec = 20
	// InventoryTimeout bounds one console request, the wait to be served included.
	InventoryTimeout = 10 * time.Second
	// minWorkBudget is the least time an adjustment must have left, once it has its turn, to be
	// worth starting: a read and a write need about this. It is at most a tenth of the timeout.
	minWorkBudget = time.Second
	// maxConsoleBody is the largest body a console route reads. The longest request is a few
	// hundred bytes.
	maxConsoleBody = 4 << 10
)

// The two actions of /api/inventory/adjust.
const (
	ActionSell  = "sell"
	ActionStock = "stock"
)

// Errors the HTTP layer maps to a status, besides ErrInvalid (400) and ErrConflict (409).
var (
	// ErrNotFound is a position that is not in the table (404).
	ErrNotFound = errors.New("not found")
	// ErrTooMany is a request over the server's rate for it, or one that gave up waiting behind
	// another adjustment, or a 429 from the table (429, with Retry-After).
	ErrTooMany = errors.New("too many requests")
	// ErrUpstream is Confluent (the table or Kafka) or the catalogue's store (DynamoDB) failing or
	// refusing (502).
	ErrUpstream = errors.New("upstream error")
	// ErrTimeout is Confluent (the table or Kafka) not answering in InventoryTimeout (504).
	ErrTimeout = errors.New("timed out")
)

// PositionReader reads one position's quantity from the Lightning Table, by primary key. The
// real one is a lightning.Querier.
type PositionReader interface {
	Lookup(ctx context.Context, topic, sku, location string) (quantity int, found bool, err error)
}

// PositionWriter writes one position to the topic and waits for the brokers' acknowledgement.
// The real one is a worker.Writer.
type PositionWriter interface {
	Write(ctx context.Context, sku, location string, quantity int32) (worker.Ack, error)
}

// The real clients are what the console is given (cmd/server).
var (
	_ PositionReader = (*lightning.Querier)(nil)
	_ PositionWriter = (*worker.Writer)(nil)
)

// consoleState is what the console keeps: the limits and the one place in line for Sell and
// Stock. It is per task, which is the whole demo: there is exactly one control task.
type consoleState struct {
	adjust  *tokenBucket
	lookup  *tokenBucket
	timeout time.Duration
	// minBudget is the least time left, once an adjustment has its turn, for it to start; at
	// most a tenth of the timeout (see Service.minBudget).
	minBudget time.Duration
	// slot holds one token while an adjustment runs, so that two adjustments never interleave
	// their read-modify-write cycles. That is all it does. It does not make a result right: the
	// table lags, so two clicks inside the lag both read the old quantity and write the same
	// one (which is the demo), and other writers (the live events, the catalogue load) can write
	// the key between a read and a write.
	slot chan struct{}
}

func newConsoleState(now time.Time) consoleState {
	return consoleState{
		adjust:    newTokenBucket(MaxAdjustmentsPerSec, MaxAdjustmentsPerSec, now),
		lookup:    newTokenBucket(MaxLookupsPerSec, MaxLookupsPerSec, now),
		timeout:   InventoryTimeout,
		minBudget: minWorkBudget,
		slot:      make(chan struct{}, 1),
	}
}

// tokenBucket admits up to burst calls at once, then rate calls per second.
type tokenBucket struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate, burst float64, now time.Time) *tokenBucket {
	return &tokenBucket{rate: rate, burst: burst, tokens: burst, last: now}
}

// allow takes a token if there is one.
func (b *tokenBucket) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d := now.Sub(b.last); d > 0 {
		b.tokens = min(b.burst, b.tokens+d.Seconds()*b.rate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Position is a sku at a location.
type Position struct {
	SKU        string `json:"sku"`
	LocationID string `json:"location_id"`
}

// AdjustRequest is what the browser may ask of Sell and Stock: the position and the action.
type AdjustRequest struct {
	SKU        string `json:"sku"`
	LocationID string `json:"location_id"`
	Action     string `json:"action"`
}

// QueryResult is a look-up of one position. Quantity is null when the table has no row for it.
type QueryResult struct {
	SKU        string    `json:"sku"`
	LocationID string    `json:"location_id"`
	Found      bool      `json:"found"`
	Quantity   *int      `json:"quantity"`
	LatencyMS  float64   `json:"latency_ms"`
	QueriedAt  time.Time `json:"queried_at"`
}

// AdjustResult is one Sell or Stock, as Kafka acknowledged it. It says nothing about the table.
type AdjustResult struct {
	SKU        string `json:"sku"`
	LocationID string `json:"location_id"`
	Action     string `json:"action"`
	// PreviousQuantity is what the table said just before the write, which may itself lag.
	PreviousQuantity int `json:"previous_quantity"`
	// WrittenQuantity is what was produced to the topic.
	WrittenQuantity int `json:"written_quantity"`
	// AckMS is how long Kafka took to acknowledge the record (the first write after the task
	// started also connects).
	AckMS     float64   `json:"ack_ms"`
	Partition int32     `json:"partition"`
	Offset    int64     `json:"offset"`
	WrittenAt time.Time `json:"written_at"`
	// Note says what the response does not: that the table shows the write.
	Note string `json:"note"`
}

const adjustNote = "Kafka acknowledged the write. The Lightning Table may still return the previous quantity for a moment: query again."

func (s *Service) consoleReady() bool {
	return s.o.Positions != nil && s.o.Writer != nil && s.o.Catalog != (catalog.Catalog{})
}

// SelectPosition returns a random position the catalogue stocks. It touches neither the table
// nor Kafka, and shares Query's bound all the same, so the three routes are bounded alike.
func (s *Service) SelectPosition() (Position, error) {
	if !s.console.lookup.allow(s.o.Now()) {
		return Position{}, tooMany(fmt.Sprintf("at most %d queries or selections per second", MaxLookupsPerSec))
	}
	sku, loc := s.sizedCatalog().Pick(rand.IntN)
	return Position{SKU: sku, LocationID: loc}, nil
}

// checkPosition refuses a sku and location the catalogue does not stock. It runs before any
// SQL or record is built from them.
func (s *Service) checkPosition(sku, location string) error {
	if !s.sizedCatalog().Stocks(sku, location) {
		return fmt.Errorf("%w: that position is not in the catalogue", ErrInvalid)
	}
	return nil
}

// requireActiveTable refuses the console while the table is not ACTIVE, as it refuses the loads.
func (s *Service) requireActiveTable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.table.phase != lightning.PhaseActive {
		return fmt.Errorf("%w: the Lightning Table is not active yet", ErrConflict)
	}
	return nil
}

// minBudget is the least time that must be left after an adjustment gets its turn: a second, or a
// tenth of the timeout if that is less.
func (s *Service) minBudget() time.Duration {
	return min(s.console.minBudget, s.console.timeout/10)
}

func tooMany(what string) error {
	return fmt.Errorf("%w: %s; wait a moment", ErrTooMany, what)
}

// QueryPosition looks one position up in the Lightning Table. The latency is the client's: the
// request sent to the answer read, as the load generator measures it.
func (s *Service) QueryPosition(ctx context.Context, p Position) (QueryResult, error) {
	if err := s.checkPosition(p.SKU, p.LocationID); err != nil {
		return QueryResult{}, err
	}
	if err := s.requireActiveTable(); err != nil {
		return QueryResult{}, err
	}
	if !s.console.lookup.allow(s.o.Now()) {
		return QueryResult{}, tooMany(fmt.Sprintf("at most %d queries per second", MaxLookupsPerSec))
	}
	ctx, cancel := context.WithTimeout(ctx, s.console.timeout)
	defer cancel()
	start := time.Now()
	qty, found, err := s.o.Positions.Lookup(ctx, s.o.Topic, p.SKU, p.LocationID)
	elapsed := time.Since(start)
	if err != nil {
		return QueryResult{}, s.lookupFailure(err, "operation", "query", "sku", p.SKU, "location", p.LocationID)
	}
	res := QueryResult{SKU: p.SKU, LocationID: p.LocationID, Found: found, LatencyMS: ms(elapsed), QueriedAt: s.o.Now().UTC()}
	if found {
		res.Quantity = &qty
	}
	return res, nil
}

// AdjustPosition is Sell and Stock: read the quantity from the table, write it minus or plus
// one to the topic, and report what Kafka acknowledged. One adjustment runs at a time.
//
// The whole request, the wait for its turn included, takes at most the console's timeout. A
// request that is still waiting for its turn when the browser leaves is dropped and writes
// nothing. Once it has its turn, the read and the write belong together: they are finished or
// abandoned within the timeout whether or not the browser is still there.
func (s *Service) AdjustPosition(ctx context.Context, req AdjustRequest) (AdjustResult, error) {
	var delta int
	switch req.Action {
	case ActionSell:
		delta = -1
	case ActionStock:
		delta = 1
	default:
		return AdjustResult{}, fmt.Errorf("%w: the action is %q or %q", ErrInvalid, ActionSell, ActionStock)
	}
	if err := s.checkPosition(req.SKU, req.LocationID); err != nil {
		return AdjustResult{}, err
	}
	if err := s.requireActiveTable(); err != nil {
		return AdjustResult{}, err
	}
	if !s.console.adjust.allow(s.o.Now()) {
		return AdjustResult{}, tooMany(fmt.Sprintf("at most %d adjustments per second", MaxAdjustmentsPerSec))
	}
	// which position and action this is, for every log line of a failure of it
	at := []any{"operation", "adjust", "sku", req.SKU, "location", req.LocationID, "action", req.Action}
	deadline := time.Now().Add(s.console.timeout)
	waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
	defer cancelWait()
	select {
	case s.console.slot <- struct{}{}:
		defer func() { <-s.console.slot }()
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return AdjustResult{}, ctx.Err() // the browser left while it waited: nothing is read or written
		}
		// Busy is ours, not Confluent's: it is the same answer as the rate bound, and the browser
		// may ask again at once.
		slog.With(at...).Info("A console adjustment gave up waiting for another to finish", "timeout", s.console.timeout.String())
		return AdjustResult{}, tooMany("another adjustment is still running")
	}
	// With the browser gone and the turn free, both cases of the select were ready and Go picks
	// one at random: a request whose browser has left starts nothing, whichever it picked.
	if err := ctx.Err(); err != nil {
		return AdjustResult{}, err
	}
	// A turn that came with almost no time left cannot finish a read and a write, and a write that
	// is started and then cut off at the deadline is the worst answer there is ("may or may not").
	// It is the same busy answer as a turn that never came, and nothing has been read yet.
	if left := time.Until(deadline); left < s.minBudget() {
		slog.With(at...).Info("A console adjustment had too little time left to start", "left", left.Round(time.Millisecond).String(), "timeout", s.console.timeout.String())
		return AdjustResult{}, tooMany("there was too little time left to start")
	}
	// It has its turn: from here on the read and the write are not tied to the browser.
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()

	prev, found, err := s.o.Positions.Lookup(ctx, s.o.Topic, req.SKU, req.LocationID)
	if err != nil {
		return AdjustResult{}, s.lookupFailure(err, at...)
	}
	switch {
	case !found:
		return AdjustResult{}, fmt.Errorf("%w: that position is not in the Lightning Table. Load the catalogue first, and wait for it to finish", ErrNotFound)
	case prev < 0 || prev > catalog.MaxQuantity:
		return AdjustResult{}, fmt.Errorf("%w: the table holds a quantity outside 0 to %d, which the console does not adjust", ErrConflict, catalog.MaxQuantity)
	case delta < 0 && prev == 0:
		return AdjustResult{}, fmt.Errorf("%w: nothing to sell: the quantity is 0", ErrConflict)
	case delta > 0 && prev == catalog.MaxQuantity:
		return AdjustResult{}, fmt.Errorf("%w: the shelf is full: the quantity is %d, the most the demo writes", ErrConflict, catalog.MaxQuantity)
	}
	next := prev + delta
	// A slow read can leave a sliver of time. A write started with that is doomed: cut off at the
	// deadline it would be answered "may or may not have been written", and it is better not to send
	// it. Nothing has been written, and the answer says so.
	if left := time.Until(deadline); left < s.minBudget() {
		return AdjustResult{}, s.notSent(append(at, "previous", prev, "quantity", next, "left", left.Round(time.Millisecond).String())...)
	}
	ack, err := s.o.Writer.Write(ctx, req.SKU, req.LocationID, int32(next))
	if err != nil {
		return AdjustResult{}, s.writeFailure(err, append(at, "previous", prev, "quantity", next)...)
	}
	res := AdjustResult{
		SKU: req.SKU, LocationID: req.LocationID, Action: req.Action,
		PreviousQuantity: prev, WrittenQuantity: next,
		AckMS: ms(ack.Elapsed), Partition: ack.Partition, Offset: ack.Offset,
		WrittenAt: s.o.Now().UTC(), Note: adjustNote,
	}
	slog.Info("The console wrote a position", "sku", req.SKU, "location", req.LocationID, "action", req.Action,
		"previous", prev, "written", next, "partition", ack.Partition, "offset", ack.Offset, "ack_ms", res.AckMS)
	return res, nil
}

// lookupFailure turns an error of the look-up into one for the browser: a fixed message for
// each kind of failure, with the HTTP status when the table refused. What the other side said
// (Confluent's detail, a network error with its addresses) goes to the log only, one line and at
// most 300 runes, so it is not handed to whoever holds the cookie.
//
// at says which position the look-up was for (alternating keys and values, as slog takes them),
// so that a failure in the log can be traced to a position and an action.
func (s *Service) lookupFailure(err error, at ...any) error {
	lg := slog.With(at...)
	var se *lightning.StatusError
	switch {
	case errors.Is(err, context.Canceled):
		// The browser went away: nobody is waiting for an answer. The error is ours and fixed, not
		// the upstream's, so that no text of the other side can reach a browser by this path.
		return fmt.Errorf("request cancelled: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		lg.Warn("The Lightning Table did not answer a console look-up in time", "timeout", s.console.timeout.String())
		return fmt.Errorf("%w: the Lightning Table did not answer in %s", ErrTimeout, s.console.timeout)
	case errors.Is(err, lightning.ErrRateLimited):
		lg.Warn("The Lightning Table rate limited a console look-up")
		return tooMany("the Lightning Table is rate limiting queries (429)")
	case errors.Is(err, lightning.ErrNotFound):
		lg.Warn("The Lightning Table was not available to a console look-up (404)")
		return fmt.Errorf("%w: the Lightning Table is not available yet (404)", ErrConflict)
	case errors.Is(err, lightning.ErrAsync):
		lg.Warn("The Lightning Table answered a console look-up asynchronously (202)")
		return fmt.Errorf("%w: the Lightning Table answered asynchronously (202), which the demo does not follow", ErrUpstream)
	case errors.As(err, &se):
		lg.Warn("The Lightning Table refused a console look-up", "status", se.Status, "error", oneLine(err.Error()))
		return fmt.Errorf("%w: the Lightning Table refused the query (HTTP %d). The control task's log has the detail", ErrUpstream, se.Status)
	case errors.Is(err, lightning.ErrUnexpectedAnswer):
		lg.Warn("The Lightning Table answered a console look-up with an unexpected shape", "error", oneLine(err.Error()))
		return fmt.Errorf("%w: the Lightning Table's answer is not the documented shape. The control task's log has the detail", ErrUpstream)
	}
	lg.Warn("Could not reach the Lightning Table for a console look-up", "error", oneLine(err.Error()))
	return fmt.Errorf("%w: could not reach the Lightning Table. The control task's log has the detail", ErrUpstream)
}

// notSent is the answer when the time ran out after the read and before the write was sent. Kafka
// was never contacted, so nothing was written (unlike a write that timed out in flight, which may
// or may not have been). It is the busy 429, the same condition as a turn that came too late, and
// the browser may ask again at once. at says which position, as for the other failures.
func (s *Service) notSent(at ...any) error {
	slog.With(at...).Warn("A console write was not sent: the time ran out after the read", "timeout", s.console.timeout.String())
	return tooMany("the time ran out after the read and before the write was sent, so nothing was written")
}

// writeFailure turns an error of the write into one for the browser, with a fixed message as
// lookupFailure does. A write that ended with no acknowledgement may still be in the topic, and
// the message says so. A record that could not be built was never sent, and the message says
// that instead.
//
// at says which position and action the write was for, and what it would have written.
func (s *Service) writeFailure(err error, at ...any) error {
	lg := slog.With(at...)
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("request cancelled: %w", context.Canceled)
	case errors.Is(err, worker.ErrNotSent):
		// The context had ended before the record was handed over, so Kafka was never contacted. It
		// wraps DeadlineExceeded, and must not be answered like a write that timed out in flight.
		return s.notSent(at...)
	case errors.Is(err, context.DeadlineExceeded):
		lg.Warn("A console write was not acknowledged in time", "timeout", s.console.timeout.String())
		return fmt.Errorf("%w: Kafka did not acknowledge the write in %s. The record may or may not have been written: query to see what the table has", ErrTimeout, s.console.timeout)
	case errors.Is(err, worker.ErrQuantity), errors.Is(err, worker.ErrEncode):
		lg.Error("A console record could not be built", "error", oneLine(err.Error()))
		return errors.New("internal error: the record could not be built, and nothing was written")
	}
	lg.Warn("Kafka did not acknowledge a console write", "error", oneLine(err.Error()))
	return fmt.Errorf("%w: Kafka did not acknowledge the write. The record may or may not have been written: query to see what the table has. The control task's log has the detail", ErrUpstream)
}

// oneLine returns s on a single line, at most 300 runes: what upstream said, kept short for the
// log.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// consoleHandler wraps a console handler so that it answers 503 while the console is off (a
// setting was wrong, or the control task was not given one), and reads at most maxConsoleBody
// bytes of the request.
func (s *Service) consoleHandler(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.consoleReady() {
			writeError(w, http.StatusServiceUnavailable, errors.New("the inventory console is not available"))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxConsoleBody)
		h(w, r)
	}
}

func (s *Service) handleSelect(w http.ResponseWriter, r *http.Request) {
	p, err := s.SelectPosition()
	if err != nil {
		s.writeConsoleError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Service) handleInventoryQuery(w http.ResponseWriter, r *http.Request) {
	var p Position
	if !decode(w, r, &p) {
		return
	}
	res, err := s.QueryPosition(r.Context(), p)
	if err != nil {
		s.writeConsoleError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Service) handleAdjust(w http.ResponseWriter, r *http.Request) {
	var req AdjustRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := s.AdjustPosition(r.Context(), req)
	if err != nil {
		s.writeConsoleError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeConsoleError answers with the error's status. A request whose browser has gone gets
// nothing, as for the charts. A refused rate says when to come back.
func (s *Service) writeConsoleError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return
	}
	code := statusFor(err)
	if code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	writeError(w, code, err)
}
