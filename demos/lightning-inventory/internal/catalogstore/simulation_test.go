package catalogstore

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// condAPI is a one-table DynamoDB that evaluates the only two conditions the simulation item
// uses: attribute_not_exists(#r) and #r = :old, where #r is the revision. It keeps what it is
// given, and records how it was asked.
type condAPI struct {
	mu    sync.Mutex
	items map[string]map[string]types.AttributeValue
	gets  []*dynamodb.GetItemInput
	puts  []*dynamodb.PutItemInput
	// beforePut, when set, runs inside PutItem before the condition is checked, with the lock
	// released: another writer getting in between the read and the write.
	beforePut func(n int)
	getErr    error
	putErr    error
	// afterPut, when set, runs after a write has been committed and returns what the caller is told:
	// the reply that is lost (an error), or the failed condition of an SDK retry that found the write
	// of its first attempt.
	afterPut func(n int) error
}

func (f *condAPI) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, in)
	if f.getErr != nil {
		return nil, f.getErr
	}
	id := in.Key["id"].(*types.AttributeValueMemberS).Value
	return &dynamodb.GetItemOutput{Item: f.items[id]}, nil
}

func (f *condAPI) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.mu.Lock()
	f.puts = append(f.puts, in)
	n, hook := len(f.puts), f.beforePut
	f.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return nil, f.putErr
	}
	id := in.Item["id"].(*types.AttributeValueMemberS).Value
	cur := f.items[id]
	switch aws.ToString(in.ConditionExpression) {
	case "":
	case "attribute_not_exists(#r)":
		if _, has := cur["rev"]; has {
			return nil, &types.ConditionalCheckFailedException{}
		}
	case "#r = :old":
		got, has := cur["rev"]
		if !has || !reflect.DeepEqual(got, in.ExpressionAttributeValues[":old"]) {
			return nil, &types.ConditionalCheckFailedException{}
		}
	default:
		panic("a condition this fake does not know: " + aws.ToString(in.ConditionExpression))
	}
	if in.ConditionExpression != nil && in.ExpressionAttributeNames["#r"] != "rev" {
		panic("the condition's #r is not the revision")
	}
	if f.items == nil {
		f.items = map[string]map[string]types.AttributeValue{}
	}
	f.items[id] = in.Item
	if f.afterPut != nil {
		if err := f.afterPut(len(f.puts)); err != nil {
			return nil, err
		}
	}
	return &dynamodb.PutItemOutput{}, nil
}

func (f *condAPI) item() map[string]types.AttributeValue {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.items[SimulationID]
}

func (f *condAPI) set(id string, item map[string]types.AttributeValue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.items == nil {
		f.items = map[string]map[string]types.AttributeValue{}
	}
	f.items[id] = item
}

func newSim() (*Dynamo, *condAPI) {
	api := &condAPI{}
	return &Dynamo{API: api, Table: "demo-catalogue", Now: func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) }}, api
}

func flag(item map[string]types.AttributeValue, load string) (value, present bool) {
	v, ok := item["run_"+load].(*types.AttributeValueMemberBOOL)
	return ok && v.Value, ok
}

func rev(item map[string]types.AttributeValue) string {
	if v, ok := item["rev"].(*types.AttributeValueMemberN); ok {
		return v.Value
	}
	return ""
}

func TestTheFirstClaimWinsAndASecondOneLoses(t *testing.T) {
	d, api := newSim()
	ctx := context.Background()
	won, err := d.Claim(ctx, []string{"events"})
	if err != nil || !slices.Equal(won, []string{"events"}) {
		t.Fatalf("the first claim: %v, %v", won, err)
	}
	item := api.item()
	if on, _ := flag(item, "events"); !on || rev(item) != "1" || item["id"].(*types.AttributeValueMemberS).Value != "simulation" {
		t.Fatalf("%+v", item)
	}
	if _, has := item["version"]; has {
		t.Error("the item carries a layout version: it is optional attributes only")
	}
	// The write is one PutItem, conditional on there being no revision yet, in the one table.
	in := api.puts[0]
	if aws.ToString(in.TableName) != "demo-catalogue" || aws.ToString(in.ConditionExpression) != "attribute_not_exists(#r)" {
		t.Fatalf("%+v", in)
	}
	g := api.gets[0]
	if !aws.ToBool(g.ConsistentRead) || g.Key["id"].(*types.AttributeValueMemberS).Value != "simulation" {
		t.Fatalf("the read is not a consistent read of the simulation item: %+v", g)
	}

	puts := len(api.puts)
	won, err = d.Claim(ctx, []string{"events"})
	if err != nil || len(won) != 0 {
		t.Fatalf("a second claim: %v, %v", won, err)
	}
	if len(api.puts) != puts {
		t.Error("a claim that lost wrote to the table")
	}
}

func TestEachLoadIsClaimedOnItsOwn(t *testing.T) {
	d, api := newSim()
	ctx := context.Background()
	if won, err := d.Claim(ctx, []string{"by_key"}); err != nil || !slices.Equal(won, []string{"by_key"}) {
		t.Fatal(won, err)
	}
	// "Start all" with one already running wins the other two.
	won, err := d.Claim(ctx, []string{"by_sku", "by_locations", "by_key", "by_sku"})
	if err != nil || !slices.Equal(won, []string{"by_sku", "by_locations"}) {
		t.Fatalf("%v, %v", won, err)
	}
	item := api.item()
	for _, l := range []string{"by_sku", "by_locations", "by_key"} {
		if on, _ := flag(item, l); !on {
			t.Errorf("%s is not marked as running", l)
		}
	}
	if _, present := flag(item, "events"); present {
		t.Error("the events were never claimed and have a flag")
	}
	if rev(item) != "2" {
		t.Errorf("revision %s, want 2: one write per claim that won", rev(item))
	}
	// The second write was conditional on the revision it read.
	in := api.puts[1]
	if aws.ToString(in.ConditionExpression) != "#r = :old" || in.ExpressionAttributeValues[":old"].(*types.AttributeValueMemberN).Value != "1" {
		t.Fatalf("%+v", in)
	}
}

func TestReleaseStopsALoadAndWritesNothingWhenNoneRuns(t *testing.T) {
	d, api := newSim()
	ctx := context.Background()
	if err := d.Release(ctx, []string{"events"}); err != nil {
		t.Fatal(err)
	}
	if len(api.puts) != 0 || api.item() != nil {
		t.Fatalf("a release of nothing wrote %d items", len(api.puts))
	}
	if _, err := d.Claim(ctx, []string{"events", "by_sku"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Release(ctx, []string{"events"}); err != nil {
		t.Fatal(err)
	}
	item := api.item()
	if on, present := flag(item, "events"); on || !present {
		t.Fatalf("events: running %v, present %v: a stop writes false", on, present)
	}
	if on, _ := flag(item, "by_sku"); !on {
		t.Fatal("a release of the events stopped a scenario")
	}
	// After a stop the load can be claimed again.
	if won, err := d.Claim(ctx, []string{"events"}); err != nil || len(won) != 1 {
		t.Fatalf("%v, %v", won, err)
	}
}

// Another writer that claims the same load between the read and the write is the winner: the
// write fails its condition, the item is read again, and the load is lost.
func TestARaceForTheSameLoadIsLost(t *testing.T) {
	d, api := newSim()
	api.beforePut = func(n int) {
		if n == 1 {
			// The other writer gets in first.
			api.set("simulation", map[string]types.AttributeValue{
				"id": &types.AttributeValueMemberS{Value: "simulation"}, "rev": num(1),
				"run_events": &types.AttributeValueMemberBOOL{Value: true},
			})
		}
	}
	won, err := d.Claim(context.Background(), []string{"events"})
	if err != nil || len(won) != 0 {
		t.Fatalf("%v, %v: the claim that raced must lose", won, err)
	}
	if len(api.puts) != 1 {
		t.Errorf("%d writes: the loser must read again and stop, not write over the winner", len(api.puts))
	}
}

// A race for another load is lost only as far as the read goes: the claim tries again, from the
// item as the other writer left it, and keeps what they wrote.
func TestARaceForAnotherLoadIsRetried(t *testing.T) {
	d, api := newSim()
	api.beforePut = func(n int) {
		if n == 1 {
			api.set("simulation", map[string]types.AttributeValue{
				"id": &types.AttributeValueMemberS{Value: "simulation"}, "rev": num(7),
				"run_by_key": &types.AttributeValueMemberBOOL{Value: true},
			})
		}
	}
	won, err := d.Claim(context.Background(), []string{"events"})
	if err != nil || !slices.Equal(won, []string{"events"}) {
		t.Fatalf("%v, %v", won, err)
	}
	item := api.item()
	if on, _ := flag(item, "by_key"); !on {
		t.Error("the other writer's claim was overwritten")
	}
	if on, _ := flag(item, "events"); !on || rev(item) != "8" {
		t.Errorf("%+v", item)
	}
}

func TestAClaimThatKeepsLosingTheRaceGivesUp(t *testing.T) {
	d, api := newSim()
	api.beforePut = func(n int) {
		api.set("simulation", map[string]types.AttributeValue{
			"id": &types.AttributeValueMemberS{Value: "simulation"}, "rev": num(int64(100 + n)),
		})
	}
	_, err := d.Claim(context.Background(), []string{"events"})
	if !errors.Is(err, ErrContended) || len(api.puts) != simAttempts {
		t.Fatalf("%v after %d writes, want ErrContended after %d", err, len(api.puts), simAttempts)
	}
}

// The item has optional attributes only: whatever is in it, a claim is never refused for its
// layout, and attributes it does not know are kept.
func TestADamagedOrForeignItemIsNeverAnError(t *testing.T) {
	for name, item := range map[string]map[string]types.AttributeValue{
		"no revision, a flag already true": {"run_events": &types.AttributeValueMemberBOOL{Value: true}, "run_by_key": &types.AttributeValueMemberBOOL{Value: true}},
		"a revision that is a string":      {"rev": &types.AttributeValueMemberS{Value: "three"}, "run_events": &types.AttributeValueMemberBOOL{Value: false}},
		"a flag that is not a boolean":     {"rev": num(4), "run_events": &types.AttributeValueMemberS{Value: "yes"}},
		"a negative revision":              {"rev": num(-5)},
		"a layout of its own":              {"version": num(99), "rev": num(2), "something_new": &types.AttributeValueMemberS{Value: "kept"}},
	} {
		d, api := newSim()
		item["id"] = &types.AttributeValueMemberS{Value: "simulation"}
		api.set("simulation", item)
		won, err := d.Claim(context.Background(), []string{"events", "by_sku"})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got := api.item()
		if on, _ := flag(got, "by_sku"); !on {
			t.Errorf("%s: by_sku not claimed: %+v", name, got)
		}
		if name != "no revision, a flag already true" && !slices.Contains(won, "events") {
			t.Errorf("%s: events not won (%v): a flag that is not true is not running", name, won)
		}
		if name == "no revision, a flag already true" && slices.Contains(won, "events") {
			t.Errorf("%s: events won although they were running", name)
		}
		if name == "a layout of its own" {
			if v, ok := got["something_new"].(*types.AttributeValueMemberS); !ok || v.Value != "kept" || got["version"] == nil {
				t.Errorf("%s: an attribute this version does not know was dropped: %+v", name, got)
			}
		}
		if rev(got) == "" {
			t.Errorf("%s: no numeric revision written back: %+v", name, got)
		}
	}
}

// The catalogue's own item and the simulation's are separate: neither write touches the other, a
// simulation item that is garbage does not stop the catalogue from loading, and the catalogue's
// reader never sees the simulation's layout (which would make the control task exit).
func TestTheCatalogueAndTheSimulationDoNotMeet(t *testing.T) {
	d, api := newSim()
	ctx := context.Background()
	if err := d.Save(ctx, sample()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Claim(ctx, []string{"events"}); err != nil {
		t.Fatal(err)
	}
	got, found, err := d.Load(ctx)
	if err != nil || !found || !reflect.DeepEqual(got.Normalised(), sample().Normalised()) {
		t.Fatalf("the catalogue changed after a claim: %+v, %v, %v", got, found, err)
	}
	// Garbage in the simulation's item.
	api.set("simulation", map[string]types.AttributeValue{
		"id": &types.AttributeValueMemberS{Value: "simulation"}, "version": num(42), "run_events": &types.AttributeValueMemberS{Value: "?"},
		"rev": &types.AttributeValueMemberBOOL{Value: true},
	})
	if got, found, err := d.Load(ctx); err != nil || !found || got.SKUs != 100 {
		t.Fatalf("a damaged simulation item stopped the catalogue's load: %v, %v", found, err)
	}
	// Saving the catalogue leaves the simulation's item alone.
	before := api.item()
	if err := d.Save(ctx, sample()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(api.item(), before) {
		t.Error("Save changed the simulation's item")
	}
	// An item of the catalogue's layout is never the simulation's: its id differs.
	for _, p := range api.puts {
		id := p.Item["id"].(*types.AttributeValueMemberS).Value
		if id == "simulation" && p.Item["skus"] != nil {
			t.Error("the simulation's item has the catalogue's attributes")
		}
	}
}

func TestErrorsOfTheTableAreWrapped(t *testing.T) {
	boom := errors.New("AccessDeniedException")
	d, api := newSim()
	api.getErr = boom
	if _, err := d.Claim(context.Background(), []string{"events"}); !errors.Is(err, boom) || !strings.Contains(err.Error(), "could not read the simulation's state") {
		t.Fatalf("%v", err)
	}
	d, api = newSim()
	api.putErr = boom
	if _, err := d.Claim(context.Background(), []string{"events"}); !errors.Is(err, boom) || !strings.Contains(err.Error(), "could not save the simulation's state") {
		t.Fatalf("%v", err)
	}
	if err := d.Release(context.Background(), []string{"events"}); err != nil {
		t.Fatalf("a release of nothing is no write, so no error: %v", err)
	}
}

func TestOnlyLoadNamesBecomeAttributeNames(t *testing.T) {
	d, api := newSim()
	for _, bad := range []string{"", "Events", "by key", "run_events\"", "1events", strings.Repeat("a", 33), "events#"} {
		if _, err := d.Claim(context.Background(), []string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
		if err := d.Release(context.Background(), []string{bad}); err == nil {
			t.Errorf("%q accepted by Release", bad)
		}
	}
	if len(api.puts)+len(api.gets) != 0 {
		t.Error("a bad name reached the table")
	}
	if won, err := d.Claim(context.Background(), nil); err != nil || won != nil || len(api.gets) != 0 {
		t.Errorf("an empty claim: %v, %v, %d reads", won, err, len(api.gets))
	}
}

// The simulation is bounded as a whole, so a start does not wait for ever behind a table that
// does not answer.
func TestAClaimHasADeadline(t *testing.T) {
	d, _ := newSim()
	d.API = &blockedAPI{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := d.Claim(ctx, []string{"events"}); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

type blockedAPI struct{}

func (blockedAPI) GetItem(ctx context.Context, _ *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockedAPI) PutItem(ctx context.Context, _ *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestTheMemorySimulationClaimsLikeTheTable(t *testing.T) {
	m := NewMemorySimulation()
	ctx := context.Background()
	if won, err := m.Claim(ctx, []string{"events", "by_sku"}); err != nil || !slices.Equal(won, []string{"events", "by_sku"}) {
		t.Fatal(won, err)
	}
	if won, _ := m.Claim(ctx, []string{"events", "by_key"}); !slices.Equal(won, []string{"by_key"}) {
		t.Fatalf("%v", won)
	}
	if err := m.Release(ctx, []string{"events"}); err != nil {
		t.Fatal(err)
	}
	if got := m.Running(); !slices.Equal(got, []string{"by_key", "by_sku"}) {
		t.Fatalf("%v", got)
	}
	if _, err := m.Claim(ctx, []string{"No"}); err == nil {
		t.Error("a bad name was accepted")
	}
	// Both implementations are a Simulation.
	var _ Simulation = (*Dynamo)(nil)
	var _ Simulation = m
}

// Many claimers at once: exactly one wins each load, whichever implementation arbitrates. For the
// table the revision is what makes one winner: each claimer reads, then writes if nobody wrote
// in between, and reads again if somebody did.
func TestExactlyOneConcurrentClaimWins(t *testing.T) {
	d, _ := newSim()
	for name, sim := range map[string]Simulation{"memory": NewMemorySimulation(), "table": d} {
		var wg sync.WaitGroup
		var mu sync.Mutex
		total := 0
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				won, err := sim.Claim(context.Background(), []string{"events"})
				if err != nil && !errors.Is(err, ErrContended) {
					t.Error(err)
				}
				mu.Lock()
				total += len(won)
				mu.Unlock()
			}()
		}
		wg.Wait()
		if total != 1 {
			t.Errorf("%s: %d winners, want 1", name, total)
		}
	}
}

// A conditional write that is committed and whose answer is lost leaves the table saying "running"
// for a claim that was never reported. The store tells the truth about what it knows: an error, or
// a claim that reads as lost. Putting the table right is the release that the server owes, and it
// works on what the table holds, whatever the lost write left there.
func TestAClaimWhoseAnswerIsLostIsSettledByARelease(t *testing.T) {
	t.Run("the reply is lost", func(t *testing.T) {
		d, api := newSim()
		boom := errors.New("RequestCanceled")
		api.afterPut = func(n int) error {
			if n == 1 {
				return boom
			}
			return nil
		}
		won, err := d.Claim(context.Background(), []string{"events"})
		if !errors.Is(err, boom) || len(won) != 0 {
			t.Fatalf("%v, %v", won, err)
		}
		if on, _ := flag(api.item(), "events"); !on {
			t.Fatal("the test needs the write to have gone through")
		}
		if err := d.Release(context.Background(), []string{"events"}); err != nil {
			t.Fatal(err)
		}
		if on, present := flag(api.item(), "events"); on || !present {
			t.Fatalf("running %v, present %v after the release", on, present)
		}
		if won, err := d.Claim(context.Background(), []string{"events"}); err != nil || len(won) != 1 {
			t.Fatalf("%v, %v", won, err)
		}
	})

	t.Run("the retry finds the first attempt's write", func(t *testing.T) {
		d, api := newSim()
		api.afterPut = func(n int) error {
			if n == 1 {
				return &types.ConditionalCheckFailedException{} // what the SDK's retry is told
			}
			return nil
		}
		won, err := d.Claim(context.Background(), []string{"events"})
		// The store re-reads, sees the flag set, and has nothing to win: it reads as a lost claim. The
		// server tells it from another's by its own engine, which is not running the load.
		if err != nil || len(won) != 0 {
			t.Fatalf("%v, %v", won, err)
		}
		if on, _ := flag(api.item(), "events"); !on {
			t.Fatal("the test needs the write to have gone through")
		}
		if err := d.Release(context.Background(), []string{"events"}); err != nil {
			t.Fatal(err)
		}
		if won, err := d.Claim(context.Background(), []string{"events"}); err != nil || len(won) != 1 {
			t.Fatalf("after the release: %v, %v", won, err)
		}
	})
}
