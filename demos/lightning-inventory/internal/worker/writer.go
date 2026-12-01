package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"lightninginv/internal/catalog"
)

// SyncSender produces one record and waits for the brokers' acknowledgement. The real one is
// a KafkaSender.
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

// Writer produces single positions and waits for each acknowledgement, where Producer queues
// a stream of them. The console's Sell and Stock use it. It builds the record with the
// Producer's own Codec.Record, so a key and value are the ones the Lightning Table expects.
type Writer struct {
	Codec  *Codec
	Sender SyncSender
}

// Write produces the position and returns when it is acknowledged. The error is nil only if
// the brokers acknowledged the record. When ctx ends while the record is in flight the error
// is ctx's, and the record may or may not have been written.
//
// The quantity is 0..catalog.MaxQuantity, the range of every other writer of the topic, and
// the sku and location are not checked here: the caller decides what it may write.
func (w *Writer) Write(ctx context.Context, sku, location string, quantity int32) (Ack, error) {
	if quantity < 0 || quantity > catalog.MaxQuantity {
		return Ack{}, fmt.Errorf("%w: %d", ErrQuantity, quantity)
	}
	key, value, err := w.Codec.Record(sku, location, quantity)
	if err != nil {
		return Ack{}, fmt.Errorf("could not encode the record: %w", err)
	}
	start := time.Now()
	partition, offset, err := w.Sender.SendSync(ctx, key, value)
	elapsed := time.Since(start)
	if err != nil {
		return Ack{}, err
	}
	return Ack{Partition: partition, Offset: offset, Elapsed: elapsed}, nil
}
