package worker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"runtime"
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
// itself when it is released, and says what became of a record whose caller had gone, with the
// position it was for.
func TestWriterReturnsAtItsDeadlineWhateverTheSenderDoes(t *testing.T) {
	logs := &lockedBuffer{}
	codec, _ := NewCodec(1)
	bs := newBlockingSync()
	w := &Writer{Codec: codec, Sender: bs, Logger: slog.New(slog.NewTextHandler(logs, nil))}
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

	// the record is acknowledged after the caller left: nothing is stuck, and the log says which
	// position it was for
	close(bs.release)
	select {
	case <-bs.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the sender's goroutine did not end")
	}
	line := waitForLog(t, logs, "A write was acknowledged after its request gave up")
	for _, want := range []string{"sku=SKU-0000001", "location=LOC-0002", "quantity=5", "partition=4", "offset=400"} {
		if !strings.Contains(line, want) {
			t.Fatalf("the late-ack line lacks %s: %s", want, line)
		}
	}
	if strings.Contains(line, "error") || strings.Contains(line, "<nil>") {
		t.Fatalf("an acknowledged write logs no error: %s", line)
	}
}

// waitForLog waits for a log line holding msg and returns it.
func waitForLog(t *testing.T, logs *lockedBuffer, msg string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, msg) {
				return line
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log line %q:\n%s", msg, logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A write that is acknowledged in time is not logged as abandoned.
func TestWriterInTimeLogsNothingAboutGivingUp(t *testing.T) {
	logs := &lockedBuffer{}
	codec, _ := NewCodec(1)
	w := &Writer{Codec: codec, Sender: &fakeSync{}, Logger: slog.New(slog.NewTextHandler(logs, nil))}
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

// ackAtTheDeadline acknowledges the moment its context ends, as a broker's answer can land just as
// a deadline passes.
type ackAtTheDeadline struct {
	fail bool
	sent *atomic.Int64 // how many records reached the sender
}

func (a ackAtTheDeadline) SendSync(ctx context.Context, _ string, _ []byte) (int32, int64, error) {
	a.sent.Add(1)
	<-ctx.Done()
	if a.fail {
		return 0, 0, errors.New("NOT_ENOUGH_REPLICAS")
	}
	return 3, 33, nil
}

// An outcome that lands as the deadline passes is never lost. A record that reached the sender ends
// in one of two ways, and exactly one: Write returns the sender's outcome (a success if it was an
// ack), or Write gave up and the sender's goroutine logs what became of the record. Both are ready
// at once in this test, so which one wins varies, and every run must still account for every
// record. (A write whose ctx had ended before it began sends nothing, and is not counted.)
func TestAnOutcomeAtTheDeadlineIsNeverLost(t *testing.T) {
	for _, fail := range []bool{false, true} {
		logs := &lockedBuffer{}
		codec, _ := NewCodec(1)
		sent := &atomic.Int64{}
		w := &Writer{Codec: codec, Sender: ackAtTheDeadline{fail, sent}, Logger: slog.New(slog.NewTextHandler(logs, nil))}
		const n = 400
		var returnedAck, returnedErr, gaveUp, neverSent int
		for i := 0; i < n; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			go cancel()
			ack, err := w.Write(ctx, "SKU-0000001", "LOC-0002", 5)
			switch {
			case err == nil:
				if ack.Partition != 3 || ack.Offset != 33 {
					t.Fatalf("a success with the wrong ack: %+v", ack)
				}
				returnedAck++
			case errors.Is(err, context.Canceled):
				gaveUp++
			default:
				returnedErr++ // the sender's own failure, returned because it finished first
			}
		}
		msg := "A write was acknowledged after its request gave up"
		if fail {
			msg = "A write failed after its request gave up"
		}
		// every record that reached the sender and whose write gave up is logged once, and no other
		want := func() int { return int(sent.Load()) - returnedAck - returnedErr }
		deadline := time.Now().Add(5 * time.Second)
		for strings.Count(logs.String(), msg) < want() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond) // a duplicate would show by now
		if logged := strings.Count(logs.String(), msg); logged != want() {
			t.Fatalf("fail=%v: %d records gave up after reaching the sender and %d were logged (%d acks and %d failures were returned)", fail, want(), logged, returnedAck, returnedErr)
		}
		neverSent = gaveUp - want()
		if neverSent < 0 || returnedAck+returnedErr+gaveUp != n {
			t.Fatalf("fail=%v: %d+%d+%d outcomes for %d writes (%d never sent)", fail, returnedAck, returnedErr, gaveUp, n, neverSent)
		}
		if fail && returnedAck != 0 || !fail && returnedErr != 0 {
			t.Fatalf("fail=%v: acks %d, failures %d", fail, returnedAck, returnedErr)
		}
		if !fail && strings.Contains(logs.String(), "<nil>") {
			t.Fatalf("an acknowledged write logs error=<nil>:\n%s", logs.String())
		}
	}
}

// A ctx that has ended before Write starts sends nothing, so a record is never written behind a
// response that says the request timed out.
func TestWriterSendsNothingForAnEndedContext(t *testing.T) {
	codec, _ := NewCodec(1)
	fs := &fakeSync{}
	w := &Writer{Codec: codec, Sender: fs}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancel2 := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel2()
	<-expired.Done()
	for i := 0; i < 200; i++ {
		// nothing was sent, and the error says so, and is still the context's
		if _, err := w.Write(cancelled, "SKU-0000001", "LOC-0002", 5); !errors.Is(err, ErrNotSent) || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled: %v", err)
		}
		if _, err := w.Write(expired, "SKU-0000001", "LOC-0002", 5); !errors.Is(err, ErrNotSent) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expired: %v", err)
		}
	}
	if n := len(fs.records()); n != 0 {
		t.Fatalf("%d records were sent for a request that had ended", n)
	}
}

// Writes that were given up on do not leave their goroutines behind: each ends once its sender
// does, whether or not anyone is still waiting for it. The count is taken before the writes and
// again after the senders are released, and the goroutines of the abandoned writes must be there in
// between (or the test measures nothing) and gone after.
func TestAbandonedWritesLeaveNoGoroutineBehind(t *testing.T) {
	codec, _ := NewCodec(1)
	release := make(chan struct{})
	w := &Writer{Codec: codec, Sender: &gatedSync{release: release}, Logger: slog.New(slog.NewTextHandler(&lockedBuffer{}, nil))}
	runtime.GC()
	before := runtime.NumGoroutine()
	const n = 25
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
		if _, err := w.Write(ctx, "SKU-0000001", "LOC-0002", 5); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("write %d: %v", i, err)
		}
		cancel()
	}
	if during := runtime.NumGoroutine(); during < before+n {
		t.Fatalf("%d goroutines while %d senders wait (%d before): the test measures nothing", during, n, before)
	}
	close(release) // the senders answer, with nobody left to take it
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("%d goroutines after the senders were released, %d before: an abandoned write left one blocked", after, before)
	}
}

// gatedSync does not answer until released, and ignores its context.
type gatedSync struct{ release chan struct{} }

func (g *gatedSync) SendSync(context.Context, string, []byte) (int32, int64, error) {
	<-g.release
	return 1, 1, nil
}

// A write that failed after its caller gave up is logged on one line of at most 300 runes, whatever
// the broker's error held.
func TestALateFailureIsLoggedOnOneShortLine(t *testing.T) {
	logs := &lockedBuffer{}
	codec, _ := NewCodec(1)
	long := "NOT_ENOUGH_REPLICAS:\n\t" + strings.Repeat("é", 400)
	w := &Writer{Codec: codec, Sender: &lateFail{err: errors.New(long)}, Logger: slog.New(slog.NewTextHandler(logs, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := w.Write(ctx, "SKU-0000001", "LOC-0002", 5); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	line := waitForLog(t, logs, "A write failed after its request gave up")
	if strings.Contains(line, "\n") || strings.Contains(line, "\\n") || strings.Contains(line, "\\t") {
		t.Fatalf("the error runs over lines: %s", line)
	}
	if strings.Count(line, "é") > 300 {
		t.Fatalf("the error is longer than 300 runes: %d", strings.Count(line, "é"))
	}
	if !strings.Contains(line, "…") {
		t.Fatalf("a cut error is marked: %s", line)
	}
}

// lateFail fails after its context has ended, with err.
type lateFail struct{ err error }

func (l *lateFail) SendSync(ctx context.Context, _ string, _ []byte) (int32, int64, error) {
	<-ctx.Done()
	time.Sleep(20 * time.Millisecond) // after Write has given up
	return 0, 0, l.err
}
