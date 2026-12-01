package worker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hamba/avro/v2"
	"github.com/twmb/franz-go/pkg/kgo"

	"lightninginv/internal/catalog"
)

// syncRecord is what a fake SyncSender was given.
type syncRecord struct {
	key   string
	value []byte
}

// fakeSync acknowledges every record at a partition and offset it makes up, or fails.
type fakeSync struct {
	mu   sync.Mutex
	recs []syncRecord
	err  error
	// wait, when set, is a delay before the answer that ctx can cut short.
	wait time.Duration
}

func (f *fakeSync) SendSync(ctx context.Context, key string, value []byte) (int32, int64, error) {
	f.mu.Lock()
	f.recs = append(f.recs, syncRecord{key, value})
	n, err := len(f.recs), f.err
	f.mu.Unlock()
	if f.wait > 0 {
		select {
		case <-time.After(f.wait):
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		}
	}
	if err != nil {
		return 0, 0, err
	}
	return int32(n % 6), int64(100 + n), nil
}

func (f *fakeSync) records() []syncRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]syncRecord(nil), f.recs...)
}

// decode reads a value in the Confluent wire format back into a position, with the topic's schema.
func decode(t *testing.T, value []byte) (schemaID uint32, p Position) {
	t.Helper()
	if len(value) < 5 || value[0] != 0 {
		t.Fatalf("not the wire format: % x", value)
	}
	s, err := avro.Parse(SchemaJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := avro.Unmarshal(s, value[5:], &p); err != nil {
		t.Fatal(err)
	}
	return binary.BigEndian.Uint32(value[1:5]), p
}

func TestWriterWritesOneAcknowledgedRecord(t *testing.T) {
	codec, _ := NewCodec(100042)
	fs := &fakeSync{wait: 20 * time.Millisecond}
	w := &Writer{Codec: codec, Sender: fs}
	ack, err := w.Write(context.Background(), "SKU-0000042", "LOC-0007", 41)
	if err != nil {
		t.Fatal(err)
	}
	recs := fs.records()
	if len(recs) != 1 {
		t.Fatalf("%d records sent", len(recs))
	}
	if recs[0].key != catalog.Key("SKU-0000042", "LOC-0007") {
		t.Fatalf("key %q", recs[0].key)
	}
	id, p := decode(t, recs[0].value)
	if id != 100042 || p != (Position{SKU: "SKU-0000042", LocationID: "LOC-0007", Quantity: 41}) {
		t.Fatalf("schema id %d, value %+v", id, p)
	}
	if ack.Partition != 1 || ack.Offset != 101 {
		t.Fatalf("the ack is the sender's: %+v", ack)
	}
	if ack.Elapsed < 20*time.Millisecond || ack.Elapsed > 5*time.Second {
		t.Fatalf("elapsed %v, the sender took 20 ms", ack.Elapsed)
	}
}

// The producer and the writer build a record the same way: the same bytes for the same position.
func TestWriterAndProducerBuildTheSameRecord(t *testing.T) {
	codec, _ := NewCodec(7)
	var gotKey string
	var gotValue []byte
	p := &Producer{Codec: codec, Sender: captureSender(func(key string, value []byte) { gotKey, gotValue = key, value })}
	var ok, bad atomic.Int64
	p.send(context.Background(), "SKU-0000001", "LOC-0002", 9, &ok, &bad, nil, nil)
	if ok.Load() != 1 {
		t.Fatal("the producer did not send")
	}
	fs := &fakeSync{}
	if _, err := (&Writer{Codec: codec, Sender: fs}).Write(context.Background(), "SKU-0000001", "LOC-0002", 9); err != nil {
		t.Fatal(err)
	}
	r := fs.records()[0]
	if r.key != gotKey || string(r.value) != string(gotValue) {
		t.Fatalf("producer %q % x, writer %q % x", gotKey, gotValue, r.key, r.value)
	}
}

type captureSender func(key string, value []byte)

func (c captureSender) Send(_ context.Context, key string, value []byte, done func(error)) {
	c(key, value)
	done(nil)
}
func (c captureSender) Flush(context.Context) error { return nil }

// A quantity no writer of the topic produces is refused before anything is sent.
func TestWriterRefusesAQuantityOutOfRange(t *testing.T) {
	codec, _ := NewCodec(1)
	fs := &fakeSync{}
	w := &Writer{Codec: codec, Sender: fs}
	for _, q := range []int32{-1, -500, catalog.MaxQuantity + 1, 1 << 30} {
		if _, err := w.Write(context.Background(), "SKU-0000001", "LOC-0002", q); !errors.Is(err, ErrQuantity) {
			t.Errorf("quantity %d: %v", q, err)
		}
	}
	for _, q := range []int32{0, catalog.MaxQuantity} {
		if _, err := w.Write(context.Background(), "SKU-0000001", "LOC-0002", q); err != nil {
			t.Errorf("quantity %d: %v", q, err)
		}
	}
	if n := len(fs.records()); n != 2 {
		t.Fatalf("%d records sent, want only the two in range", n)
	}
}

func TestWriterReturnsTheSendersError(t *testing.T) {
	codec, _ := NewCodec(1)
	boom := errors.New("not enough replicas")
	w := &Writer{Codec: codec, Sender: &fakeSync{err: boom}}
	ack, err := w.Write(context.Background(), "SKU-0000001", "LOC-0002", 5)
	if !errors.Is(err, boom) || ack != (Ack{}) {
		t.Fatalf("%+v %v", ack, err)
	}
}

// The wait for an acknowledgement ends with the context, and the error says so.
func TestWriterStopsAtItsContext(t *testing.T) {
	codec, _ := NewCodec(1)
	w := &Writer{Codec: codec, Sender: &fakeSync{wait: time.Minute}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := w.Write(ctx, "SKU-0000001", "LOC-0002", 5); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the write did not stop at its deadline")
	}
}

// The real client's synchronous produce also gives up with its context, when no broker answers.
func TestKafkaSenderSyncStopsAtItsContext(t *testing.T) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers("127.0.0.1:1"), // nothing listens here
		kgo.DefaultProduceTopic("inventory_positions"),
		kgo.RequiredAcks(kgo.AllISRAcks()),
	)
	if err != nil {
		t.Fatal(err)
	}
	k := &KafkaSender{cl: cl}
	defer k.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, _, err := k.SendSync(ctx, "SKU-0000001|LOC-0002", []byte("x")); err == nil {
		t.Fatal("a record was acknowledged by no broker")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("SendSync did not stop at its deadline")
	}
}

// blockingSync does not answer until it is released, and ignores its context: the Kafka client
// cannot cancel a produce request it has already written when the producer is idempotent.
type blockingSync struct {
	release  chan struct{}
	returned chan struct{}
}

func newBlockingSync() *blockingSync {
	return &blockingSync{release: make(chan struct{}), returned: make(chan struct{})}
}

func (b *blockingSync) SendSync(context.Context, string, []byte) (int32, int64, error) {
	<-b.release
	defer close(b.returned)
	return 4, 400, nil
}

// lockedBuffer is a log destination that other goroutines may write to meanwhile.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// The write returns at its deadline even when the sender does not: a console request must not
// wait for a broker for as long as the Kafka client keeps trying. The sender's goroutine ends by
// itself when it is released, and says what became of a record whose caller had gone.
func TestWriterReturnsAtItsDeadlineWhateverTheSenderDoes(t *testing.T) {
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(old)

	codec, _ := NewCodec(1)
	bs := newBlockingSync()
	w := &Writer{Codec: codec, Sender: bs}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	type result struct {
		ack Ack
		err error
	}
	got := make(chan result, 1)
	go func() { a, e := w.Write(ctx, "SKU-0000001", "LOC-0002", 5); got <- result{a, e} }()
	var r result
	select {
	case r = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not return at its deadline: it waited for the sender")
	}
	ack, err := r.ack, r.err
	if !errors.Is(err, context.DeadlineExceeded) || ack != (Ack{}) {
		t.Fatalf("%+v %v", ack, err)
	}
	if d := time.Since(start); d < 90*time.Millisecond || d > 2*time.Second {
		t.Fatalf("returned after %v, want about the 100 ms deadline", d)
	}

	// the record is acknowledged after the caller left: nothing is stuck, and the log says so
	close(bs.release)
	select {
	case <-bs.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the sender's goroutine did not end")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "A write finished after its request gave up") {
		if time.Now().After(deadline) {
			t.Fatalf("the late acknowledgement was not logged:\n%s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if out := logs.String(); !strings.Contains(out, "partition=4") || !strings.Contains(out, "offset=400") || !strings.Contains(out, "acknowledged=true") {
		t.Fatalf("%s", out)
	}
}

// A write that is acknowledged in time is not logged as abandoned.
func TestWriterInTimeLogsNothingAboutGivingUp(t *testing.T) {
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer slog.SetDefault(old)
	codec, _ := NewCodec(1)
	w := &Writer{Codec: codec, Sender: &fakeSync{}}
	if _, err := w.Write(context.Background(), "SKU-0000001", "LOC-0002", 5); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if strings.Contains(logs.String(), "gave up") {
		t.Fatal(logs.String())
	}
}

// A record that cannot be built is its own kind of error, and nothing is sent.
func TestWriterSaysWhenARecordCannotBeBuilt(t *testing.T) {
	codec := &Codec{schema: avro.MustParse(`"int"`), id: 1} // not the topic's schema: encoding fails
	fs := &fakeSync{}
	w := &Writer{Codec: codec, Sender: fs}
	_, err := w.Write(context.Background(), "SKU-0000001", "LOC-0002", 5)
	if !errors.Is(err, ErrEncode) || errors.Is(err, ErrQuantity) {
		t.Fatalf("%v", err)
	}
	if n := len(fs.records()); n != 0 {
		t.Fatalf("%d records sent for a record that could not be built", n)
	}
}

// SendSync gives back the partition and offset the client wrote the record at, and hands the
// client the key and the value as bytes. The client is a fake here: the real one needs a broker.
func TestSendSyncReturnsWhereTheRecordWasWritten(t *testing.T) {
	var got *kgo.Record
	k := &KafkaSender{produceSync: func(_ context.Context, r *kgo.Record) (*kgo.Record, error) {
		got = r
		r.Partition, r.Offset = 5, 77 // as the client sets them once the brokers have acknowledged
		return r, nil
	}}
	p, o, err := k.SendSync(context.Background(), "SKU-0000001|LOC-0002", []byte{0, 0, 0, 0, 1, 2})
	if err != nil || p != 5 || o != 77 {
		t.Fatalf("partition %d, offset %d, %v", p, o, err)
	}
	if string(got.Key) != "SKU-0000001|LOC-0002" || !bytes.Equal(got.Value, []byte{0, 0, 0, 0, 1, 2}) {
		t.Fatalf("the client was given %q % x", got.Key, got.Value)
	}

	boom := errors.New("NOT_ENOUGH_REPLICAS")
	k = &KafkaSender{produceSync: func(context.Context, *kgo.Record) (*kgo.Record, error) {
		return &kgo.Record{Partition: 9, Offset: 9}, boom
	}}
	if p, o, err := k.SendSync(context.Background(), "k", nil); !errors.Is(err, boom) || p != 0 || o != 0 {
		t.Fatalf("a failed produce reports a position: %d %d %v", p, o, err)
	}
}
