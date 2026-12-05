package simstate

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// scnTable is the one DynamoDB item for the two condition expressions SetScenario sends, and for
// those of the other claims, which share it. It refuses any other expression.
type scnTable struct {
	mu   sync.Mutex
	item map[string]types.AttributeValue
	err  error
	ops  map[string]int
}

func (f *scnTable) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops["GetItem"]++
	if f.err != nil {
		return nil, f.err
	}
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		return nil, errors.New("an eventually consistent read")
	}
	out := map[string]types.AttributeValue{}
	for k, v := range f.item {
		out[k] = v
	}
	return &dynamodb.GetItemOutput{Item: out}, nil
}

func (f *scnTable) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops["UpdateItem"]++
	if f.err != nil {
		return nil, f.err
	}
	if f.item == nil {
		f.item = map[string]types.AttributeValue{"id": &types.AttributeValueMemberS{Value: "simulation"}}
	}
	str := func(name string) string {
		v, _ := f.item[name].(*types.AttributeValueMemberS)
		if v == nil {
			return "\x00absent"
		}
		return v.Value
	}
	if in.ConditionExpression == nil { // the simulator's release: running and updated only
		for ph, name := range in.ExpressionAttributeNames {
			if name != "running" && name != "updated" {
				return nil, errors.New("the release touched " + name)
			}
			if ph == "#r" {
				f.item[name] = in.ExpressionAttributeValues[":f"]
			}
		}
		return &dynamodb.UpdateItemOutput{}, nil
	}
	want := func(ph string) string { return in.ExpressionAttributeValues[ph].(*types.AttributeValueMemberS).Value }
	switch c := *in.ConditionExpression; c {
	case "attribute_not_exists(#s)":
		if in.ExpressionAttributeNames["#s"] != "scn_status" || str("scn_status") != "\x00absent" {
			return nil, &types.ConditionalCheckFailedException{}
		}
	case "#s = :es AND #g = :eg AND #rn = :er":
		if str("scn_status") != want(":es") || str("scn_gen") != want(":eg") || str("scn_run") != want(":er") {
			return nil, &types.ConditionalCheckFailedException{}
		}
	default:
		return nil, errors.New("unexpected condition " + c)
	}
	vals := map[string]string{"#s": ":s", "#g": ":g", "#rn": ":rn", "#d": ":d", "#f": ":f", "#sp": ":sp", "#st": ":st", "#u": ":now"}
	for ph, name := range in.ExpressionAttributeNames {
		if !strings.HasPrefix(name, "scn_") {
			return nil, errors.New("the scenario write touched " + name)
		}
		f.item[name] = in.ExpressionAttributeValues[vals[ph]]
	}
	return &dynamodb.UpdateItemOutput{}, nil
}

func newScnDynamo() (*Dynamo, *scnTable) {
	f := &scnTable{ops: map[string]int{}}
	return &Dynamo{API: f, Table: "pims-abc123-state", Now: func() time.Time { return time.Unix(0, 0) }, Log: slog.New(slog.DiscardHandler)}, f
}

func TestScenarioRecordRoundTripsThroughOneItem(t *testing.T) {
	d, f := newScnDynamo()
	ctx := context.Background()
	if rec, err := d.ScenarioRecord(ctx); err != nil || rec != (ScenarioRecord{}) {
		t.Fatalf("an empty table: %+v, %v", rec, err)
	}
	next := ScenarioRecord{Status: ScenarioRunning, Generation: "g1", Run: "r1", Day: "2026-12-08", Fail: true, Speed: 7.5, StartedMs: 1_700_000_000_123}
	if won, err := d.SetScenario(ctx, ScenarioRecord{}, next); !won || err != nil {
		t.Fatalf("first claim: %v, %v", won, err)
	}
	if rec, err := d.ScenarioRecord(ctx); err != nil || rec != next {
		t.Fatalf("read back %+v (%v), want %+v", rec, err, next)
	}
	// A second claim from nothing loses, and so does one that names a run that is not the record's.
	if won, err := d.SetScenario(ctx, ScenarioRecord{}, ScenarioRecord{Status: ScenarioRunning, Run: "r2"}); won || err != nil {
		t.Fatalf("a second claim from nothing: %v, %v", won, err)
	}
	stale := next
	stale.Run = "old"
	if won, _ := d.SetScenario(ctx, stale, ScenarioRecord{Status: ScenarioStopped, Run: "r2"}); won {
		t.Fatal("a write for another run won")
	}
	stopped := next
	stopped.Status = ScenarioStopped
	if won, err := d.SetScenario(ctx, next, stopped); !won || err != nil {
		t.Fatalf("the stop: %v, %v", won, err)
	}
	if rec, _ := d.ScenarioRecord(ctx); rec.Status != ScenarioStopped || rec.Day != "2026-12-08" {
		t.Fatalf("after the stop %+v", rec)
	}
	if !stopped.Usable("g1") || stopped.Usable("g2") || (ScenarioRecord{}).Usable("") {
		t.Error("Usable")
	}
	// Only the two calls the task role allows.
	for op := range f.ops {
		if op != "GetItem" && op != "UpdateItem" {
			t.Errorf("the store called %s", op)
		}
	}
}

func TestScenarioClaimGivesOneWinner(t *testing.T) {
	d, _ := newScnDynamo()
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := ScenarioRecord{Status: ScenarioRunning, Generation: "g1", Run: string(rune('a' + i)), Day: "2026-12-08"}
			if won, err := d.SetScenario(context.Background(), ScenarioRecord{}, rec); err != nil {
				t.Error(err)
			} else if won {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d winners", wins.Load())
	}
}

// The simulator's claim, the history's and the scenario's share an item, each in attributes of its own.
func TestTheThreeClaimsDoNotTouchEachOther(t *testing.T) {
	d, f := newScnDynamo()
	ctx := context.Background()
	f.item = map[string]types.AttributeValue{
		"id": &types.AttributeValueMemberS{Value: "simulation"}, "running": &types.AttributeValueMemberBOOL{Value: true},
		"init_status": &types.AttributeValueMemberS{Value: "done"}, "init_gen": &types.AttributeValueMemberS{Value: "g1"},
	}
	rec := ScenarioRecord{Status: ScenarioRunning, Generation: "g1", Run: "r", Day: "2026-12-08"}
	if won, err := d.SetScenario(ctx, ScenarioRecord{}, rec); !won || err != nil {
		t.Fatal(won, err)
	}
	if running, _ := d.Running(ctx); !running {
		t.Error("the scenario's write cleared the simulator's running")
	}
	if init, _ := d.InitRecord(ctx); init.Status != "done" || init.Generation != "g1" {
		t.Errorf("the scenario's write changed the history's claim: %+v", init)
	}
	if err := d.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.ScenarioRecord(ctx); got.Status != ScenarioRunning || got.Run != "r" {
		t.Errorf("the simulator's release changed the scenario's claim: %+v", got)
	}
}

func TestScenarioStoreErrorsHaveFixedText(t *testing.T) {
	d, f := newScnDynamo()
	f.err = errors.New("AccessDenied: arn:aws:dynamodb:us-east-1:123456789012:table/pims-abc123-state")
	for name, err := range map[string]error{
		"read": func() error { _, e := d.ScenarioRecord(context.Background()); return e }(),
		"write": func() error {
			_, e := d.SetScenario(context.Background(), ScenarioRecord{}, ScenarioRecord{Status: ScenarioRunning})
			return e
		}(),
	} {
		if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "arn:") {
			t.Errorf("%s: %v, want the fixed ErrUnavailable", name, err)
		}
	}
}

func TestMemoryScenarioStoreHasTheSameRules(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()
	a := ScenarioRecord{Status: ScenarioRunning, Generation: "g", Run: "a", Day: "2026-12-08"}
	if won, _ := m.SetScenario(ctx, ScenarioRecord{}, a); !won {
		t.Fatal("first claim lost")
	}
	if won, _ := m.SetScenario(ctx, ScenarioRecord{}, ScenarioRecord{Status: ScenarioRunning, Run: "b"}); won {
		t.Fatal("second claim from nothing won")
	}
	if won, _ := m.SetScenario(ctx, ScenarioRecord{Status: ScenarioRunning, Generation: "g", Run: "zzz"}, a); won {
		t.Fatal("a write for another run won")
	}
	if rec, _ := m.ScenarioRecord(ctx); rec != a {
		t.Fatalf("record = %+v", rec)
	}
	m.Err = errors.New("down")
	if _, err := m.SetScenario(ctx, a, a); err == nil {
		t.Fatal("no error from a store that is down")
	}
}
