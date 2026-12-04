package simstate

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestOnlyOneOfManyConcurrentClaimsWins(t *testing.T) {
	stores := map[string]func() Store{
		"memory": func() Store { return NewMemory() },
		"dynamo": func() Store { return &Dynamo{API: newFakeTable(), Table: "t"} },
	}
	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			s := mk()
			var wins atomic.Int32
			var wg sync.WaitGroup
			for i := 0; i < 50; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ok, err := s.Claim(context.Background())
					if err != nil {
						t.Error(err)
					}
					if ok {
						wins.Add(1)
					}
				}()
			}
			wg.Wait()
			if wins.Load() != 1 {
				t.Fatalf("%d claims won, want exactly 1", wins.Load())
			}
			if err := s.Release(context.Background()); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.Claim(context.Background()); err != nil || !ok {
				t.Fatalf("a claim after a release: %v %v", ok, err)
			}
		})
	}
}

func TestReleaseIsRepeatableAndResetSaysWhatItFound(t *testing.T) {
	stores := map[string]func() Store{
		"memory": func() Store { return NewMemory() },
		"dynamo": func() Store { return &Dynamo{API: newFakeTable(), Table: "t"} },
	}
	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := mk()
			if was, err := s.Reset(ctx); err != nil || was {
				t.Fatalf("reset of an empty table: was=%v err=%v", was, err)
			}
			if err := s.Release(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.Release(ctx); err != nil {
				t.Fatalf("a second release: %v", err)
			}
			_, _ = s.Claim(ctx)
			if was, err := s.Reset(ctx); err != nil || !was {
				t.Fatalf("reset of a running state: was=%v err=%v, want true", was, err)
			}
			if ok, _ := s.Claim(ctx); !ok {
				t.Fatal("a reset state cannot be claimed")
			}
		})
	}
}

func TestMemoryFailsEveryCallWhenToldTo(t *testing.T) {
	m := NewMemory()
	boom := errors.New("unreachable")
	m.FailWith(boom)
	if _, err := m.Claim(context.Background()); !errors.Is(err, boom) {
		t.Errorf("claim: %v", err)
	}
	if err := m.Release(context.Background()); !errors.Is(err, boom) {
		t.Errorf("release: %v", err)
	}
	if _, err := m.Reset(context.Background()); !errors.Is(err, boom) {
		t.Errorf("reset: %v", err)
	}
}

// fakeTable is a one-item DynamoDB table that understands exactly the expressions the store
// writes, so a change to them that stops being a conditional write fails here.
type fakeTable struct {
	mu     sync.Mutex
	item   map[string]types.AttributeValue
	calls  []*dynamodb.UpdateItemInput
	fail   error
	hadCtx bool
}

func newFakeTable() *fakeTable { return &fakeTable{} }

func (f *fakeTable) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	_, f.hadCtx = ctx.Deadline()
	if f.fail != nil {
		return nil, f.fail
	}
	cur, _ := f.item[attrRunning].(*types.AttributeValueMemberBOOL)
	if in.ConditionExpression != nil {
		if *in.ConditionExpression != "attribute_not_exists(#r) OR #r = :off" {
			panic("the fake understands one condition: " + *in.ConditionExpression)
		}
		if cur != nil && cur.Value {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	out := &dynamodb.UpdateItemOutput{}
	if in.ReturnValues == types.ReturnValueUpdatedOld && cur != nil {
		out.Attributes = map[string]types.AttributeValue{attrRunning: cur}
	}
	f.item = map[string]types.AttributeValue{
		attrID:      in.Key[attrID],
		attrRunning: in.ExpressionAttributeValues[valueName(*in.UpdateExpression)],
		attrUpdated: in.ExpressionAttributeValues[":now"],
	}
	return out, nil
}

// valueName picks the value the expression sets running to: ":on" or ":off".
func valueName(expr string) string {
	if expr == "SET #r = :on, #u = :now" {
		return ":on"
	}
	return ":off"
}

func TestClaimIsAConditionalWriteOnTheOneItem(t *testing.T) {
	f := newFakeTable()
	fixed := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	d := &Dynamo{API: f, Table: "apidiag-state", Now: func() time.Time { return fixed }}
	if ok, err := d.Claim(context.Background()); err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	in := f.calls[0]
	if *in.TableName != "apidiag-state" || in.Key[attrID].(*types.AttributeValueMemberS).Value != "simulation" {
		t.Errorf("wrong table or key: %v %v", *in.TableName, in.Key)
	}
	if in.ConditionExpression == nil || *in.ConditionExpression != "attribute_not_exists(#r) OR #r = :off" {
		t.Errorf("the write is not conditional on running being absent or false: %v", in.ConditionExpression)
	}
	if in.ExpressionAttributeNames["#r"] != "running" {
		t.Errorf("names: %v", in.ExpressionAttributeNames)
	}
	if !f.hadCtx {
		t.Error("the call has no timeout")
	}
	if got := f.item[attrUpdated].(*types.AttributeValueMemberS).Value; got != "2026-12-03T00:00:00Z" {
		t.Errorf("updatedAt: %q", got)
	}
	if ok, err := d.Claim(context.Background()); err != nil || ok {
		t.Errorf("a claim of a running simulation: ok=%v err=%v, want a clean loss", ok, err)
	}
}

func TestAnUnreachableTableIsAnErrorNotALoss(t *testing.T) {
	f := newFakeTable()
	f.fail = errors.New("dial tcp: i/o timeout")
	d := &Dynamo{API: f, Table: "t"}
	if ok, err := d.Claim(context.Background()); err == nil || ok {
		t.Errorf("claim: ok=%v err=%v: an unreachable table must not look like a lost claim", ok, err)
	}
	if err := d.Release(context.Background()); err == nil {
		t.Error("release hid the failure")
	}
	if _, err := d.Reset(context.Background()); err == nil {
		t.Error("reset hid the failure")
	}
}
