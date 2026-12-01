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
// therefore runs in its own goroutine, which ends by itself when the client gives up, and
// logs what became of a record whose caller had gone.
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
	type outcome struct {
		partition int32
		offset    int64
		err       error
	}
	start := time.Now()
	done := make(chan outcome, 1) // buffered: the goroutine never waits for a caller that left
	var abandoned atomic.Bool
	go func() {
		p, o, err := w.Sender.SendSync(ctx, key, value)
		if abandoned.Load() {
			slog.Warn("A write finished after its request gave up", "partition", p, "offset", o, "acknowledged", err == nil, "error", err, "after", time.Since(start).Round(time.Millisecond).String())
		}
		done <- outcome{p, o, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return Ack{}, r.err
		}
		return Ack{Partition: r.partition, Offset: r.offset, Elapsed: time.Since(start)}, nil
	case <-ctx.Done():
		abandoned.Store(true)
		return Ack{}, ctx.Err()
	}
}
