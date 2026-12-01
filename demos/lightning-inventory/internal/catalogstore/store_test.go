package catalogstore

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"lightninginv/internal/catalog"
)

// fakeAPI is a one-table DynamoDB that keeps what it is given, and records how it was asked.
type fakeAPI struct {
	mu       sync.Mutex
	items    map[string]map[string]types.AttributeValue // by id
	gets     []*dynamodb.GetItemInput
	puts     []*dynamodb.PutItemInput
	getErr   error
	putErr   error
	deadline bool // whether the last call's context had a deadline
}

func (f *fakeAPI) GetItem(ctx context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, in)
	_, f.deadline = ctx.Deadline()
	if f.getErr != nil {
		return nil, f.getErr
	}
	id := in.Key["id"].(*types.AttributeValueMemberS).Value
	return &dynamodb.GetItemOutput{Item: f.items[id]}, nil
}

func (f *fakeAPI) PutItem(ctx context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts = append(f.puts, in)
	_, f.deadline = ctx.Deadline()
	if f.putErr != nil {
		return nil, f.putErr
	}
	if f.items == nil {
		f.items = map[string]map[string]types.AttributeValue{}
	}
	f.items[in.Item["id"].(*types.AttributeValueMemberS).Value] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func newDynamo() (*Dynamo, *fakeAPI) {
	api := &fakeAPI{}
	return &Dynamo{API: api, Table: "demo-catalogue", Now: func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }}, api
}

func sample() Record {
	return Record{
		SKUs: 100, Locations: 5, SizeLocked: true,
		Epoch: 1_764_000_003, Active: true, ShardsDone: []int{0, 7, 63}, Loaded: 1234, Errors: 2,
		Started: time.Date(2026, 12, 1, 9, 59, 0, 123456789, time.UTC),
	}
}

func TestRoundTrip(t *testing.T) {
	d, _ := newDynamo()
	for name, r := range map[string]Record{
		"a load under way":     sample(),
		"nothing done":         {SKUs: 1_000_000, Locations: 2000},
		"size fixed by events": {SKUs: 10, Locations: 3, SizeLocked: true},
		"all shards": func() Record {
			r := sample()
			r.ShardsDone = nil
			for i := 0; i < catalog.Shards; i++ {
				r.ShardsDone = append(r.ShardsDone, i)
			}
			return r
		}(),
	} {
		if err := d.Save(context.Background(), r); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, found, err := d.Load(context.Background())
		if err != nil || !found {
			t.Fatalf("%s: %v, found %v", name, err, found)
		}
		if !reflect.DeepEqual(got.Normalised(), r.Normalised()) {
			t.Errorf("%s: read back %+v, saved %+v", name, got, r)
		}
	}
}

func TestNothingSavedIsNotAnError(t *testing.T) {
	d, api := newDynamo()
	r, found, err := d.Load(context.Background())
	if err != nil || found || !reflect.DeepEqual(r, Record{}) {
		t.Fatalf("%+v, %v, %v", r, found, err)
	}
	// A consistent read of the one item, in the one table.
	in := api.gets[0]
	if aws.ToString(in.TableName) != "demo-catalogue" || !aws.ToBool(in.ConsistentRead) || in.Key["id"].(*types.AttributeValueMemberS).Value != "catalogue" {
		t.Fatalf("%+v", in)
	}
}

func TestSaveWritesOneItemAndReplacesIt(t *testing.T) {
	d, api := newDynamo()
	if err := d.Save(context.Background(), sample()); err != nil {
		t.Fatal(err)
	}
	second := Record{SKUs: 7, Locations: 7, SizeLocked: true, Epoch: 9, Active: true}
	if err := d.Save(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	if len(api.items) != 1 {
		t.Fatalf("%d items", len(api.items))
	}
	got, _, _ := d.Load(context.Background())
	if len(got.ShardsDone) != 0 || !got.Started.IsZero() || got.SKUs != 7 {
		t.Fatalf("the second save left parts of the first: %+v", got)
	}
	in := api.puts[0]
	if aws.ToString(in.TableName) != "demo-catalogue" || in.ConditionExpression != nil {
		t.Fatalf("%+v", in)
	}
	// Written for a person looking at the table, and for the layout.
	if v := in.Item["updated"].(*types.AttributeValueMemberS).Value; v != "2026-12-01T10:00:00Z" {
		t.Errorf("updated %q", v)
	}
	if v := in.Item["version"].(*types.AttributeValueMemberN).Value; v != "1" {
		t.Errorf("version %q", v)
	}
}

// DynamoDB refuses an empty set: a record with no shard done must not write the attribute.
func TestNoShardDoneWritesNoSet(t *testing.T) {
	d, api := newDynamo()
	if err := d.Save(context.Background(), Record{SKUs: 5, Locations: 5}); err != nil {
		t.Fatal(err)
	}
	if _, ok := api.puts[0].Item["shards_done"]; ok {
		t.Fatal("an empty shards_done was written")
	}
	if _, ok := api.puts[0].Item["started"]; ok {
		t.Fatal("a zero started was written")
	}
}

func TestEveryCallHasADeadline(t *testing.T) {
	d, api := newDynamo()
	d.Save(context.Background(), sample())
	if !api.deadline {
		t.Error("Save had no deadline")
	}
	api.deadline = false
	d.Load(context.Background())
	if !api.deadline {
		t.Error("Load had no deadline")
	}
}

func TestErrorsAreWrappedAndKeepTheirCause(t *testing.T) {
	d, api := newDynamo()
	boom := errors.New("AccessDeniedException: not allowed")
	api.getErr, api.putErr = boom, boom
	_, _, err := d.Load(context.Background())
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "could not read") {
		t.Errorf("Load: %v", err)
	}
	// A store that could not be reached may answer next time: it is not a record that is not usable.
	if errors.Is(err, ErrNotUsable) {
		t.Error("an unreachable store was reported as a record that is not usable")
	}
	if err := d.Save(context.Background(), sample()); !errors.Is(err, boom) || !strings.Contains(err.Error(), "could not save") {
		t.Errorf("Save: %v", err)
	}
}

func TestAnInvalidRecordIsNotSent(t *testing.T) {
	d, api := newDynamo()
	bad := sample()
	bad.ShardsDone = []int{64}
	if err := d.Save(context.Background(), bad); err == nil {
		t.Fatal("saved")
	}
	if len(api.puts) != 0 {
		t.Fatal("an invalid record was sent to DynamoDB")
	}
}

// An item that no control wrote is refused rather than carried on from.
func TestACorruptItemIsRefused(t *testing.T) {
	good := encode(sample(), time.Now())
	clone := func() map[string]types.AttributeValue {
		m := map[string]types.AttributeValue{}
		for k, v := range good {
			m[k] = v
		}
		return m
	}
	for name, mutate := range map[string]func(map[string]types.AttributeValue){
		"no size":             func(m map[string]types.AttributeValue) { delete(m, "skus") },
		"a text size":         func(m map[string]types.AttributeValue) { m["skus"] = &types.AttributeValueMemberS{Value: "100"} },
		"a fraction":          func(m map[string]types.AttributeValue) { m["skus"] = &types.AttributeValueMemberN{Value: "1.5"} },
		"a size too large":    func(m map[string]types.AttributeValue) { m["skus"] = &types.AttributeValueMemberN{Value: "1000001"} },
		"no flag":             func(m map[string]types.AttributeValue) { delete(m, "size_locked") },
		"a number for a flag": func(m map[string]types.AttributeValue) { m["active"] = &types.AttributeValueMemberN{Value: "1"} },
		"another layout":      func(m map[string]types.AttributeValue) { m["version"] = &types.AttributeValueMemberN{Value: "2"} },
		"no layout":           func(m map[string]types.AttributeValue) { delete(m, "version") },
		"a shard out of range": func(m map[string]types.AttributeValue) {
			m["shards_done"] = &types.AttributeValueMemberNS{Value: []string{"64"}}
		},
		"shards as a list": func(m map[string]types.AttributeValue) {
			m["shards_done"] = &types.AttributeValueMemberSS{Value: []string{"1"}}
		},
		"a bad start": func(m map[string]types.AttributeValue) {
			m["started"] = &types.AttributeValueMemberS{Value: "yesterday"}
		},
		"a negative count":     func(m map[string]types.AttributeValue) { m["loaded"] = &types.AttributeValueMemberN{Value: "-1"} },
		"active with no epoch": func(m map[string]types.AttributeValue) { m["epoch"] = &types.AttributeValueMemberN{Value: "0"} },
		"a load on a free size": func(m map[string]types.AttributeValue) {
			m["size_locked"] = &types.AttributeValueMemberBOOL{Value: false}
		},
	} {
		m := clone()
		mutate(m)
		d, api := newDynamo()
		api.items = map[string]map[string]types.AttributeValue{"catalogue": m}
		_, found, err := d.Load(context.Background())
		if err == nil || found {
			t.Errorf("%s: read as found=%v, err=%v", name, found, err)
			continue
		}
		// Reading it again will not help, and the log line is one line.
		if !errors.Is(err, ErrNotUsable) || strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: %q is not a one-line ErrNotUsable", name, err)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := sample().Validate(); err != nil {
		t.Fatal(err)
	}
	dup := sample()
	dup.ShardsDone = []int{3, 3}
	progress := Record{SKUs: 5, Locations: 5, Loaded: 1}
	for name, r := range map[string]Record{
		"no size":             {},
		"a duplicate shard":   dup,
		"progress, no load":   progress,
		"too many shards":     func() Record { r := sample(); r.ShardsDone = make([]int, 65); return r }(),
		"negative epoch":      {SKUs: 5, Locations: 5, Epoch: -1},
		"an epoch, free size": {SKUs: 5, Locations: 5, Epoch: 3},
	} {
		if r.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
