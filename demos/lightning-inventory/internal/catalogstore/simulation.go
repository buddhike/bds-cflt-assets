package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// This file keeps which loads run (the live events, and each query scenario) as a second item of
// the same table, with id "simulation". It is what makes a second Start a no-op: a Start is a
// conditional write that sets the load from absent or false to true, and only the task that wins
// it starts the load.
//
// The item has optional attributes only, so an item of an older layout, a missing item and a
// damaged one all read as "nothing runs". It is never read through decode (which refuses any
// layout but its own and makes the control task exit): a damaged simulation item must not be able
// to stop the task. Its own item is the only one it writes, and the catalogue's item is the only
// one Save writes, so neither can overwrite the other.
//
// The task role allows GetItem and PutItem only, so the conditional write is a PutItem of the
// whole item, guarded by a revision counter (rev): read the item, change the flags, write it
// back if rev is still what was read, and read again if it is not.

// SimulationID is the key of the item that keeps which loads run.
const SimulationID = "simulation"

const (
	attrRev   = "rev"
	runPrefix = "run_"
)

// simTimeout bounds one Claim or Release as a whole, whatever each call to DynamoDB takes: a start
// waits for it.
const simTimeout = 8 * time.Second

// simAttempts is how often a Claim or Release reads the item again after losing the race for the
// revision. A race needs another writer, and there is one control task, so one retry is for a
// write that crossed itself; the rest are slack.
const simAttempts = 4

// ErrContended is a Claim or Release that kept losing the race for the item's revision.
var ErrContended = errors.New("the simulation's state kept changing under the write")

// loadName is what a load may be called: it becomes part of an attribute name.
var loadName = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

// Simulation keeps which loads run. A load is named by a short lower-case word: "events", or a
// query scenario's name.
type Simulation interface {
	// Claim marks each load as running, for those that are not running already, and returns the
	// ones it marked: the loads this caller won. A load that was already running is not in the
	// answer, and nothing is written when none was won.
	Claim(ctx context.Context, loads []string) (won []string, err error)
	// Release marks each load as stopped. Nothing is written when none was running.
	Release(ctx context.Context, loads []string) error
}

// cleanLoads checks the names and drops repeats, keeping the order.
func cleanLoads(loads []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, n := range loads {
		if !loadName.MatchString(n) {
			return nil, fmt.Errorf("%q is not a load name", n)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}

// Claim implements Simulation.
func (d *Dynamo) Claim(ctx context.Context, loads []string) ([]string, error) {
	return d.setRunning(ctx, loads, true)
}

// Release implements Simulation.
func (d *Dynamo) Release(ctx context.Context, loads []string) error {
	_, err := d.setRunning(ctx, loads, false)
	return err
}

// setRunning moves each load to run and returns those that changed.
func (d *Dynamo) setRunning(ctx context.Context, loads []string, run bool) ([]string, error) {
	names, err := cleanLoads(loads)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, nil
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	ctx, cancel := context.WithTimeout(ctx, simTimeout)
	defer cancel()
	for range simAttempts {
		item, err := d.getSimulation(ctx)
		if err != nil {
			return nil, err
		}
		var changed []string
		for _, n := range names {
			if running(item, n) != run {
				changed = append(changed, n)
			}
		}
		if len(changed) == 0 {
			return nil, nil
		}
		next := maps.Clone(item)
		if next == nil {
			next = map[string]types.AttributeValue{}
		}
		next[attrID] = &types.AttributeValueMemberS{Value: SimulationID}
		for _, n := range changed {
			next[runPrefix+n] = &types.AttributeValueMemberBOOL{Value: run}
		}
		next[attrRev] = num(nextRev(item[attrRev]))
		next[attrUpdated] = &types.AttributeValueMemberS{Value: now().UTC().Format(time.RFC3339)}

		in := &dynamodb.PutItemInput{TableName: aws.String(d.Table), Item: next, ExpressionAttributeNames: map[string]string{"#r": attrRev}}
		if old, ok := item[attrRev]; ok {
			// The revision read, whatever type it is: a damaged one is replaced, once.
			in.ConditionExpression = aws.String("#r = :old")
			in.ExpressionAttributeValues = map[string]types.AttributeValue{":old": old}
		} else {
			in.ConditionExpression = aws.String("attribute_not_exists(#r)")
		}
		_, err = d.API.PutItem(ctx, in)
		var lost *types.ConditionalCheckFailedException
		switch {
		case err == nil:
			if run {
				return changed, nil
			}
			return nil, nil
		case errors.As(err, &lost):
			continue
		default:
			return nil, fmt.Errorf("could not save the simulation's state: %w", err)
		}
	}
	return nil, ErrContended
}

// getSimulation reads the item, strongly consistent. A missing item is a nil map.
func (d *Dynamo) getSimulation(ctx context.Context) (map[string]types.AttributeValue, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	out, err := d.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(d.Table),
		Key:            map[string]types.AttributeValue{attrID: &types.AttributeValueMemberS{Value: SimulationID}},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return nil, fmt.Errorf("could not read the simulation's state: %w", err)
	}
	if len(out.Item) == 0 {
		return nil, nil
	}
	return out.Item, nil
}

// running says whether the item marks load as running. Anything that is not a true boolean is not.
func running(item map[string]types.AttributeValue, load string) bool {
	v, ok := item[runPrefix+load].(*types.AttributeValueMemberBOOL)
	return ok && v.Value
}

// nextRev is the revision after the one read: a number plus one, and 1 for none or a damaged one.
func nextRev(cur types.AttributeValue) int64 {
	v, ok := cur.(*types.AttributeValueMemberN)
	if !ok {
		return 1
	}
	n, err := strconv.ParseInt(v.Value, 10, 64)
	if err != nil || n < 0 || n >= 1<<62 {
		return 1
	}
	return n + 1
}

// MemorySimulation is a Simulation in memory: the arbiter when no table is configured, and the
// fake the tests use. It is safe for concurrent use.
type MemorySimulation struct {
	mu  sync.Mutex
	run map[string]bool
}

// NewMemorySimulation returns an empty one: nothing runs.
func NewMemorySimulation() *MemorySimulation { return &MemorySimulation{run: map[string]bool{}} }

// Claim implements Simulation.
func (m *MemorySimulation) Claim(_ context.Context, loads []string) ([]string, error) {
	names, err := cleanLoads(loads)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var won []string
	for _, n := range names {
		if !m.run[n] {
			m.run[n] = true
			won = append(won, n)
		}
	}
	return won, nil
}

// Release implements Simulation.
func (m *MemorySimulation) Release(_ context.Context, loads []string) error {
	names, err := cleanLoads(loads)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range names {
		delete(m.run, n)
	}
	return nil
}

// Running lists the loads marked as running, sorted.
func (m *MemorySimulation) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for n, on := range m.run {
		if on {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
