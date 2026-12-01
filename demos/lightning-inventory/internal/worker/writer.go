package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"lightninginv/internal/catalog"
)

// SyncSender produces one record and waits for the brokers' acknowledgement. The real one is
// a KafkaSender. It may keep waiting after ctx ends: Writer does not depend on it to stop.
type SyncSender interface {
	SendSync(ctx context.Context, key string, value []byte) (partition int32, offset int64, err error)
}

var _ SyncSender = (*KafkaSender)(nil)

// Ack is what the brokers acknowledged for one record.
type Ack struct {
	Partition int32
	Offset    int64
	// Elapsed is the time from handing the record to the client to its acknowledgement.
	Elapsed time.Duration
}

// ErrQuantity is a quantity no writer of the topic may produce: negative stock, or more than
// the catalogue's largest.
var ErrQuantity = errors.New("quantity out of range")

// ErrEncode is a record that could not be built. Nothing was sent: it is a fault in the code or
// the schema, not in the cluster, and the record was not written.
var ErrEncode = errors.New("could not encode the record")

// Writer produces single positions and waits for each acknowledgement, where Producer queues
// a stream of them. The console's Sell and Stock use it. It builds the record with the
// Producer's own Codec.Record, so a key and value are the ones the Lightning Table expects.
type Writer struct {
	Codec  *Codec
	Sender SyncSender
	// Logger is where Write says what became of a record whose caller had given up. slog's
	// default when nil, taken when Write starts, so a write that outlives its caller (or its
	// test) logs where it began.
	Logger *slog.Logger
}

func (w *Writer) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}

// Write produces the position and returns when it is acknowledged. The error is nil only if
// the brokers acknowledged the record. When ctx ends first the error is ctx's, and the record
// may or may not have been written.
//
// Write returns at ctx's deadline whatever the sender does. The Kafka client cannot cancel a
// produce request it has already written when the producer is idempotent (franz-go's
// AllowIdempotentProduceCancellation would allow it at the price of duplicates), so
// KafkaSender.SendSync can keep waiting for a broker for as long as the request timeout and
// the retries last, which is much longer than a request of the console may take. The sender
// therefore runs in its own goroutine, which ends by itself when the client gives up.
//
// The outcome is handed over exactly once. The goroutine and Write each try to claim it with a
// compare-and-swap, and whoever loses acts on it: if the sender finished first, Write returns its
// outcome, even when ctx ended at the same moment (an ack that lands as the deadline passes is a
// success, not a loss); if Write gave up first, the goroutine logs what became of the record, with
// its position, so a "may or may not have been written" can be traced.
//
// A ctx that has ended before Write starts sends nothing: the caller has been told it timed out,
// and a record must not still be written behind that answer.
//
// The quantity is 0..catalog.MaxQuantity, the range of every other writer of the topic, and
// the sku and location are not checked here: the caller decides what it may write.
func (w *Writer) Write(ctx context.Context, sku, location string, quantity int32) (Ack, error) {
	if quantity < 0 || quantity > catalog.MaxQuantity {
		return Ack{}, fmt.Errorf("%w: %d", ErrQuantity, quantity)
	}
	key, value, err := w.Codec.Record(sku, location, quantity)
	if err != nil {
		return Ack{}, fmt.Errorf("%w: %v", ErrEncode, err)
	}
	if err := ctx.Err(); err != nil {
		return Ack{}, err
	}
	lg := w.logger().With("sku", sku, "location", location, "quantity", quantity)
	type outcome struct {
		partition int32
		offset    int64
		err       error
	}
	const (
		inFlight   = 0
		senderWon  = 1 // the sender finished first: Write returns its outcome
		callerLeft = 2 // Write gave up first: the sender logs its outcome
	)
	var state atomic.Int32
	start := time.Now()
	done := make(chan outcome, 1) // buffered: the sender never waits for a caller that left
	go func() {
		p, o, err := w.Sender.SendSync(ctx, key, value)
		if state.CompareAndSwap(inFlight, senderWon) {
			done <- outcome{p, o, err}
			return
		}
		after := time.Since(start).Round(time.Millisecond).String()
		if err != nil {
			lg.Warn("A write failed after its request gave up", "error", err, "after", after)
			return
		}
		lg.Warn("A write was acknowledged after its request gave up", "partition", p, "offset", o, "after", after)
	}()
	result := func(r outcome) (Ack, error) {
		if r.err != nil {
			return Ack{}, r.err
		}
		return Ack{Partition: r.partition, Offset: r.offset, Elapsed: time.Since(start)}, nil
	}
	select {
	case r := <-done:
		return result(r)
	case <-ctx.Done():
		if state.CompareAndSwap(inFlight, callerLeft) {
			return Ack{}, ctx.Err()
		}
		return result(<-done) // the sender finished first, as ctx ended: it is posting its outcome now
	}
}
