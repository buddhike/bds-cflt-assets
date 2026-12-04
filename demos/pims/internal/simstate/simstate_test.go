package simstate

import (
	"bytes"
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

// fakeTable behaves like the one item DynamoDB holds, for the two expressions the store
// sends. It refuses a call that is not on the table and key it was built for, so a
// store that wrote somewhere else would fail.
type fakeTable struct {
	mu      sync.Mutex
	table   string
	running *bool // nil: the attribute is absent
	err     error
	calls   atomic.Int32
	lastCnd string
}

func (f *fakeTable) check(table *string, key map[string]types.AttributeValue) error {
	if table == nil || *table != f.table {
		return errors.New("wrong table")
	}
	if k, ok := key["id"].(*types.AttributeValueMemberS); !ok || k.Value != "simulation" || len(key) != 1 {
		return errors.New("wrong key")
	}
	return nil
}

func (f *fakeTable) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if err := f.check(in.TableName, in.Key); err != nil {
		return nil, err
	}
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		return nil, errors.New("the read must be strongly consistent")
	}
	out := &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{}}
	if f.running != nil {
		out.Item["running"] = &types.AttributeValueMemberBOOL{Value: *f.running}
	}
	return out, nil
}

func (f *fakeTable) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if err := f.check(in.TableName, in.Key); err != nil {
		return nil, err
	}
	if in.ConditionExpression != nil {
		f.lastCnd = *in.ConditionExpression
		if f.running != nil && *f.running {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	to := in.ExpressionAttributeValues[":t"]
	if to == nil {
		to = in.ExpressionAttributeValues[":f"]
	}
	v := to.(*types.AttributeValueMemberBOOL).Value
	f.running = &v
	return &dynamodb.UpdateItemOutput{}, nil
}

func newDynamo() (*Dynamo, *fakeTable) {
	f := &fakeTable{table: "pims-abc123-state"}
	return &Dynamo{API: f, Table: f.table, Now: func() time.Time { return time.Unix(0, 0) }}, f
}

func TestOnlyOneOfManyClaimsWinsUntilItIsReleased(t *testing.T) {
	d, _ := newDynamo()
	for name, s := range map[string]Store{"DynamoDB": d, "memory": NewMemory()} {
		var wins atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				won, err := s.Claim(context.Background())
				if err != nil {
					t.Error(err)
				}
				if won {
					wins.Add(1)
				}
			}()
		}
		wg.Wait()
		if wins.Load() != 1 {
			t.Errorf("%s: %d claims won, want 1", name, wins.Load())
		}
		if err := s.Release(context.Background()); err != nil {
			t.Fatal(err)
		}
		if won, _ := s.Claim(context.Background()); !won {
			t.Errorf("%s: a claim after a release lost", name)
		}
	}
}

func TestTheClaimIsAConditionalWriteOnAbsentOrFalse(t *testing.T) {
	d, f := newDynamo()
	if won, err := d.Claim(context.Background()); !won || err != nil {
		t.Fatalf("first claim: %v %v", won, err)
	}
	if f.lastCnd != "attribute_not_exists(#r) OR #r = :f" {
		t.Errorf("condition = %q", f.lastCnd)
	}
}

func TestRunningReadsTheRecord(t *testing.T) {
	d, f := newDynamo()
	if r, err := d.Running(context.Background()); r || err != nil {
		t.Errorf("empty table: %v %v", r, err)
	}
	_, _ = d.Claim(context.Background())
	if r, _ := d.Running(context.Background()); !r {
		t.Error("a claimed record reads as not running")
	}
	_ = d.Release(context.Background())
	if r, _ := d.Running(context.Background()); r {
		t.Error("a released record reads as running")
	}
	if f.running == nil || *f.running {
		t.Error("release did not write running=false")
	}
}

// The cause of a DynamoDB failure can name the role, the account and the table (an AccessDenied
// does), so it goes to the store's own log and never into an error that reaches a client.
const awsDenial = "operation error DynamoDB: UpdateItem, https response error StatusCode: 400, RequestID: 0F, api error AccessDeniedException: " +
	"User: arn:aws:sts::123456789012:assumed-role/pims-abc123-task/9f is not authorized to perform: dynamodb:UpdateItem on resource: " +
	"arn:aws:dynamodb:us-east-1:123456789012:table/pims-abc123-state"

func TestAnUnreachableTableIsAnErrorNotALostClaimAndItsCauseStaysInTheLog(t *testing.T) {
	d, f := newDynamo()
	var logged bytes.Buffer
	d.Log = slog.New(slog.NewTextHandler(&logged, nil))
	f.err = errors.New(awsDenial)
	won, claimErr := d.Claim(context.Background())
	if claimErr == nil || won {
		t.Fatalf("Claim = %v, %v: a store that cannot be reached must not say the start may go ahead or that it lost", won, claimErr)
	}
	releaseErr := d.Release(context.Background())
	_, runningErr := d.Running(context.Background())
	for name, err := range map[string]error{"Claim": claimErr, "Release": releaseErr, "Running": runningErr} {
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %v is not ErrUnavailable", name, err)
		}
		for _, secret := range []string{"arn:", "123456789012", "pims-abc123", "AccessDenied", "RequestID", "assumed-role"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error carries %q: %v", name, secret, err)
			}
		}
	}
	// The cause is not lost: it is in the store's own log, with the call it belongs to.
	for _, want := range []string{"arn:aws:dynamodb", "UpdateItem", "claim", "release"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the store's log does not say %q: %s", want, logged.String())
		}
	}
}

type hangingAPI struct{ fakeTable }

func (h *hangingAPI) UpdateItem(ctx context.Context, _ *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestACallThatHangsEndsAtTheTimeout(t *testing.T) {
	d := &Dynamo{API: &hangingAPI{}, Table: "t", Timeout: 20 * time.Millisecond}
	start := time.Now()
	if _, err := d.Claim(context.Background()); err == nil {
		t.Fatal("Claim succeeded against a table that never answers")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("Claim took %v", time.Since(start))
	}
}

func TestResetStaleClearsARecordAPreviousTaskLeftRunning(t *testing.T) {
	for name, s := range map[string]interface {
		Store
		Set(bool)
	}{"memory": NewMemory()} {
		s.Set(true)
		was, err := ResetStale(context.Background(), s)
		if !was || err != nil {
			t.Fatalf("%s: ResetStale = %v, %v", name, was, err)
		}
		if r, _ := s.Running(context.Background()); r {
			t.Errorf("%s: still running after the reset", name)
		}
		if was, _ := ResetStale(context.Background(), s); was {
			t.Errorf("%s: a second reset reported a stale record", name)
		}
	}
	d, f := newDynamo()
	v := true
	f.running = &v
	if was, err := ResetStale(context.Background(), d); !was || err != nil || *f.running {
		t.Errorf("DynamoDB: ResetStale = %v, %v, running %v", was, err, *f.running)
	}
}

func TestResetStaleReportsAnUnreachableTable(t *testing.T) {
	m := NewMemory()
	m.Err = errors.New("down")
	if _, err := ResetStale(context.Background(), m); err == nil {
		t.Error("an unreachable table was not reported")
	}
}
