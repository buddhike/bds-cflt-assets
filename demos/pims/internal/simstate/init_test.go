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

// itemTable is the one DynamoDB item, with every attribute, for the two condition expressions
// SetInit sends. It refuses any other expression, so the store cannot start asking for more.
type itemTable struct {
	mu    sync.Mutex
	table string
	item  map[string]types.AttributeValue
	err   error
	calls []string
}

func (f *itemTable) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "GetItem")
	if f.err != nil {
		return nil, f.err
	}
	if *in.TableName != f.table || in.ConsistentRead == nil || !*in.ConsistentRead {
		return nil, errors.New("wrong table or an eventually consistent read")
	}
	out := map[string]types.AttributeValue{}
	for k, v := range f.item {
		out[k] = v
	}
	return &dynamodb.GetItemOutput{Item: out}, nil
}

func (f *itemTable) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "UpdateItem")
	if f.err != nil {
		return nil, f.err
	}
	if *in.TableName != f.table {
		return nil, errors.New("wrong table")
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
	switch c := *in.ConditionExpression; c {
	case "attribute_not_exists(#s) OR #s = :none":
		if in.ExpressionAttributeNames["#s"] != "init_status" || in.ExpressionAttributeValues[":none"].(*types.AttributeValueMemberS).Value != "" ||
			(str("init_status") != "\x00absent" && str("init_status") != "") {
			return nil, &types.ConditionalCheckFailedException{}
		}
	case "#s = :es AND #g = :eg AND (attribute_not_exists(#rn) OR #rn = :er)":
		run := str("init_run")
		if str("init_status") != in.ExpressionAttributeValues[":es"].(*types.AttributeValueMemberS).Value ||
			str("init_gen") != in.ExpressionAttributeValues[":eg"].(*types.AttributeValueMemberS).Value ||
			(run != "\x00absent" && run != in.ExpressionAttributeValues[":er"].(*types.AttributeValueMemberS).Value) {
			return nil, &types.ConditionalCheckFailedException{}
		}
	default:
		return nil, errors.New("unexpected condition " + c)
	}
	for ph, name := range in.ExpressionAttributeNames {
		if !strings.HasPrefix(name, "init_") {
			return nil, errors.New("the initialise write touched " + name)
		}
		switch ph {
		case "#s":
			f.item[name] = in.ExpressionAttributeValues[":s"]
		case "#g":
			f.item[name] = in.ExpressionAttributeValues[":g"]
		case "#st":
			f.item[name] = in.ExpressionAttributeValues[":st"]
		case "#se":
			f.item[name] = in.ExpressionAttributeValues[":se"]
		case "#m":
			f.item[name] = in.ExpressionAttributeValues[":m"]
		case "#r":
			f.item[name] = in.ExpressionAttributeValues[":r"]
		case "#e":
			f.item[name] = in.ExpressionAttributeValues[":e"]
		case "#rn":
			f.item[name] = in.ExpressionAttributeValues[":rn"]
		case "#u":
			f.item[name] = in.ExpressionAttributeValues[":now"]
		}
	}
	return &dynamodb.UpdateItemOutput{}, nil
}

func newItemDynamo() (*Dynamo, *itemTable) {
	f := &itemTable{table: "pims-abc123-state"}
	return &Dynamo{API: f, Table: f.table, Now: func() time.Time { return time.Unix(0, 0) }}, f
}

var loading = InitRecord{Status: InitLoading, Generation: "task-1", Start: "2026-12-05", Seed: 18446744073709551615, Months: 3, Rows: 1234567, ElapsedMs: 9876}

func TestTheInitRecordRoundTripsThroughDynamoDB(t *testing.T) {
	d, _ := newItemDynamo()
	ctx := context.Background()
	if r, err := d.InitRecord(ctx); err != nil || r != (InitRecord{}) {
		t.Fatalf("empty item: %+v %v", r, err)
	}
	if won, err := d.SetInit(ctx, InitRecord{}, loading); !won || err != nil {
		t.Fatalf("claim: %v %v", won, err)
	}
	got, err := d.InitRecord(ctx)
	if err != nil || got != loading {
		t.Fatalf("read back %+v, %v, want %+v", got, err, loading)
	}
}

func TestOnlyOneOfManyInitClaimsWins(t *testing.T) {
	d, _ := newItemDynamo()
	for name, s := range map[string]InitStore{"DynamoDB": d, "memory": NewMemory()} {
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if won, err := s.SetInit(context.Background(), InitRecord{}, loading); err != nil {
					t.Error(err)
				} else if won {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Errorf("%s: %d claims won, want 1", name, wins.Load())
		}
	}
}

func TestAWriteIsConditionalOnTheStatusAndTheGeneration(t *testing.T) {
	d, _ := newItemDynamo()
	for name, s := range map[string]InitStore{"DynamoDB": d, "memory": NewMemory()} {
		ctx := context.Background()
		if won, _ := s.SetInit(ctx, InitRecord{}, loading); !won {
			t.Fatalf("%s: claim", name)
		}
		done := loading
		done.Status = InitDone
		// A write that thinks the step is stopped, or belongs to another task, loses.
		if won, _ := s.SetInit(ctx, InitRecord{Status: InitStopped, Generation: "task-1"}, done); won {
			t.Errorf("%s: a write expecting 'stopped' won over 'loading'", name)
		}
		if won, _ := s.SetInit(ctx, InitRecord{Status: InitLoading, Generation: "task-0"}, done); won {
			t.Errorf("%s: a write expecting another task's record won", name)
		}
		if won, _ := s.SetInit(ctx, InitRecord{}, done); won {
			t.Errorf("%s: a claim over an existing record won", name)
		}
		if won, err := s.SetInit(ctx, InitRecord{Status: InitLoading, Generation: "task-1"}, done); !won || err != nil {
			t.Errorf("%s: the checkpoint did not write: %v %v", name, won, err)
		}
		if r, _ := s.InitRecord(ctx); r.Status != InitDone {
			t.Errorf("%s: status %q after the write", name, r.Status)
		}
	}
}

func TestTheInitRecordIsKeptInAttributesOfItsOwnAndReadWithTwoCalls(t *testing.T) {
	// SetInit's fake refuses any attribute that does not begin with init_, and the store only ever
	// calls GetItem and UpdateItem, the two the task's role allows.
	d, f := newItemDynamo()
	ctx := context.Background()
	if won, _ := d.SetInit(ctx, InitRecord{}, loading); !won {
		t.Fatal("claim")
	}
	f.mu.Lock()
	before := len(f.item)
	f.mu.Unlock()
	if before < 8 {
		t.Fatalf("the item has %d attributes", before)
	}
	for _, c := range f.calls {
		if c != "UpdateItem" {
			t.Errorf("call %s", c)
		}
	}
	// Dynamo.Running reads only running.
	if r, err := d.Running(ctx); err != nil || r {
		t.Errorf("Running = %v %v on an item that has only the init record", r, err)
	}
}

func TestAnUnreachableTableIsAnErrorForTheInitRecordToo(t *testing.T) {
	d, f := newItemDynamo()
	var logged strings.Builder
	d.Log = slog.New(slog.NewTextHandler(&logged, nil))
	f.err = errors.New("arn:aws:iam::123456789012:role/pims-abc123-task is not authorized")
	if _, err := d.InitRecord(context.Background()); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "arn:") {
		t.Errorf("read: %v", err)
	}
	if won, err := d.SetInit(context.Background(), InitRecord{}, loading); won || !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "arn:") {
		t.Errorf("write: %v %v", won, err)
	}
	if !strings.Contains(logged.String(), "arn:aws") {
		t.Error("the cause did not reach the store's own log")
	}
}

func TestMemoryInitFollowsItsError(t *testing.T) {
	m := NewMemory()
	m.Err = errors.New("down")
	if _, err := m.InitRecord(context.Background()); err == nil {
		t.Error("a read of an unreachable store succeeded")
	}
	if won, err := m.SetInit(context.Background(), InitRecord{}, loading); won || err == nil {
		t.Errorf("a write to an unreachable store: %v %v", won, err)
	}
}

func TestUsableMeansTheRecordIsOfThisTask(t *testing.T) {
	if (InitRecord{}).Usable("g") || loading.Usable("other") || !loading.Usable("task-1") {
		t.Error("Usable")
	}
}

func TestAStaleRunCannotOverwriteANewerOne(t *testing.T) {
	d, f := newItemDynamo()
	for name, s := range map[string]InitStore{"DynamoDB": d, "memory": NewMemory()} {
		ctx := context.Background()
		a := loading
		a.Run = "run-a"
		if won, err := s.SetInit(ctx, InitRecord{}, a); !won || err != nil {
			t.Fatalf("%s: claim: %v %v", name, won, err)
		}
		// A stop, then a press: run b takes over from the stopped record run a left.
		stopped := a
		stopped.Status = InitStopped
		if won, _ := s.SetInit(ctx, a, stopped); !won {
			t.Fatalf("%s: a's stop", name)
		}
		b := stopped
		b.Status, b.Run, b.Months = InitLoading, "run-b", 4
		if won, _ := s.SetInit(ctx, stopped, b); !won {
			t.Fatalf("%s: b's claim", name)
		}
		// Run a's goroutine, late, writes its checkpoint and its final record: both lose.
		late := a
		late.Months = 9
		if won, _ := s.SetInit(ctx, a, late); won {
			t.Errorf("%s: the stale run's checkpoint won", name)
		}
		fin := a
		fin.Status = InitStopped
		if won, _ := s.SetInit(ctx, a, fin); won {
			t.Errorf("%s: the stale run's final write won", name)
		}
		if won, _ := s.SetInit(ctx, stopped, fin); won {
			t.Errorf("%s: a write expecting the stopped record, by a run that is not b, won over b", name)
		}
		if r, _ := s.InitRecord(ctx); r != b {
			t.Errorf("%s: record = %+v, want b's %+v", name, r, b)
		}
		if name == "DynamoDB" {
			f.mu.Lock()
			f.item = nil
			f.mu.Unlock()
		}
	}
}

func TestARecordFromBeforeTheRunFieldIsOwnedByTheEmptyName(t *testing.T) {
	d, f := newItemDynamo()
	ctx := context.Background()
	if won, _ := d.SetInit(ctx, InitRecord{}, loading); !won {
		t.Fatal("claim")
	}
	f.mu.Lock()
	delete(f.item, "init_run") // as an item written by the previous version
	f.mu.Unlock()
	next := loading
	next.Run = "new"
	if won, err := d.SetInit(ctx, loading, next); !won || err != nil {
		t.Fatalf("a press over a record with no run = %v %v", won, err)
	}
}

// A claim given back before its load began is written as the zero record, and the next press claims again.
func TestAClaimGivenBackToNoneCanBeClaimedAgain(t *testing.T) {
	d, f := newItemDynamo()
	ctx := context.Background()
	if won, err := d.SetInit(ctx, InitRecord{}, loading); !won || err != nil {
		t.Fatalf("claim: %v %v", won, err)
	}
	if won, err := d.SetInit(ctx, loading, InitRecord{}); !won || err != nil {
		t.Fatalf("give back: %v %v", won, err)
	}
	if r, err := d.InitRecord(ctx); err != nil || r.Status != "" || r.Usable("task-1") {
		t.Fatalf("after the give-back: %+v, %v, want none", r, err)
	}
	if won, err := d.SetInit(ctx, InitRecord{}, loading); !won || err != nil {
		t.Fatalf("a claim over a given-back one: %v %v", won, err)
	}
	// A real claim still excludes a second one that expects none.
	if won, _ := d.SetInit(ctx, InitRecord{}, loading); won {
		t.Fatal("two claims won")
	}
	_ = f
}
