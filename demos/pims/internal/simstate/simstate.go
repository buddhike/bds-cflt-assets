// Package simstate records whether this instance's simulation is running, in a DynamoDB
// table that the instance's own Terraform makes. A start is a conditional write, so two
// people pressing Start at once get one simulation and the loser knows it lost.
//
// The table holds one item. Whether a simulation runs is its running attribute. Whether the
// Initialise step has run is the attributes that begin with init_ (see InitStore), which only
// use the same two calls. The task role allows GetItem and UpdateItem on that table and nothing
// else, and nothing here asks for more.
package simstate

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ErrUnavailable is what the DynamoDB store returns for any call that failed. Its text is fixed
// on purpose. The cause (an AWS error names the role, the account and the table) goes to the
// store's own log and nowhere a client can read it.
var ErrUnavailable = errors.New("the simulation state table could not be reached")

// Store is where the instance records that a simulation runs.
type Store interface {
	// Claim records running=true if running is absent or false. It reports whether this
	// call is the one that set it. A lost claim is not an error. An error means the
	// store could not be reached, and the caller must not start anything.
	Claim(ctx context.Context) (won bool, err error)
	// Release records running=false. It is safe to call when nothing is claimed.
	Release(ctx context.Context) error
	// Running reports what is recorded: false when nothing has ever been written.
	Running(ctx context.Context) (bool, error)
}

// ResetStale records that nothing runs, and says whether the record claimed otherwise.
// A task that has just started has no simulation, so a stored running=true was left by a
// task that ended while it ran: the demo never resumes a load nobody asked for.
func ResetStale(ctx context.Context, s Store) (wasRunning bool, err error) {
	wasRunning, err = s.Running(ctx)
	if err != nil {
		return false, err
	}
	if wasRunning {
		err = s.Release(ctx)
	}
	return wasRunning, err
}

// Memory is a Store that lives in the process. Tests use it, and so does a pipeline that
// was given no store.
type Memory struct {
	mu      sync.Mutex
	running bool
	init    InitRecord
	scn     ScenarioRecord
	// Err, when set, is what every call returns: a store that cannot be reached.
	Err error
}

// NewMemory returns an empty Memory store.
func NewMemory() *Memory { return &Memory{} }

// Claim implements Store.
func (m *Memory) Claim(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return false, m.Err
	}
	if m.running {
		return false, nil
	}
	m.running = true
	return true, nil
}

// Release implements Store.
func (m *Memory) Release(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
	}
	m.running = false
	return nil
}

// Running implements Store.
func (m *Memory) Running(context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running, m.Err
}

// Set puts the record in a state, as a task that ended mid-run would have left it.
func (m *Memory) Set(running bool) {
	m.mu.Lock()
	m.running = running
	m.mu.Unlock()
}

// API is the part of the DynamoDB client the store uses: a read and a conditional update. The
// task role allows exactly these two calls (tf/ecs.tf), and a contract test keeps this list and
// the role's actions the same: add a call here and the test fails until the role has it.
type API interface {
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

// DefaultTimeout is how long one call to DynamoDB may take. A start that cannot reach the
// table fails after this, with an error the UI shows.
const DefaultTimeout = 5 * time.Second

// ItemID is the key of the one item in the table, whose partition key is id. The task role's policy
// (tf/ecs.tf) is limited to this key with dynamodb:LeadingKeys, so the key here and in tf/state.tf
// must be the same; internal/server's contract test checks.
const ItemID = "simulation"

const (
	attrID      = "id"
	attrRunning = "running"
	attrUpdated = "updated"
)

// Dynamo is a Store in a DynamoDB table with a string partition key named id.
type Dynamo struct {
	API   API
	Table string
	// Timeout bounds each call; DefaultTimeout when zero.
	Timeout time.Duration
	// Now is the clock for the updated attribute; time.Now when nil.
	Now func() time.Time
	// Log receives the cause of a failed call. It must not reach the UI: give it
	// logging.ProcessOnly(...). slog.Default() when nil.
	Log *slog.Logger
}

// fail logs the cause of a failed call, with the call it belongs to, and returns the fixed error.
func (d *Dynamo) fail(op string, err error) error {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	log.Error("A call to the simulation state table failed", "operation", op, "table", d.Table, "error", err)
	return ErrUnavailable
}

func (d *Dynamo) key() map[string]types.AttributeValue {
	return map[string]types.AttributeValue{attrID: &types.AttributeValueMemberS{Value: ItemID}}
}

func (d *Dynamo) call(ctx context.Context) (context.Context, context.CancelFunc) {
	t := d.Timeout
	if t <= 0 {
		t = DefaultTimeout
	}
	return context.WithTimeout(ctx, t)
}

func (d *Dynamo) stamp() types.AttributeValue {
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	return &types.AttributeValueMemberS{Value: now().UTC().Format(time.RFC3339)}
}

// Claim sets running to true if it is absent or false, in one conditional write.
func (d *Dynamo) Claim(ctx context.Context) (bool, error) {
	ctx, cancel := d.call(ctx)
	defer cancel()
	_, err := d.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           aws.String(d.Table),
		Key:                 d.key(),
		UpdateExpression:    aws.String("SET #r = :t, #u = :now"),
		ConditionExpression: aws.String("attribute_not_exists(#r) OR #r = :f"),
		ExpressionAttributeNames: map[string]string{
			"#r": attrRunning,
			"#u": attrUpdated,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":t":   &types.AttributeValueMemberBOOL{Value: true},
			":f":   &types.AttributeValueMemberBOOL{Value: false},
			":now": d.stamp(),
		},
	})
	var lost *types.ConditionalCheckFailedException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &lost):
		return false, nil
	}
	return false, d.fail("claim", err)
}

// Release sets running to false.
func (d *Dynamo) Release(ctx context.Context) error {
	ctx, cancel := d.call(ctx)
	defer cancel()
	_, err := d.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(d.Table),
		Key:              d.key(),
		UpdateExpression: aws.String("SET #r = :f, #u = :now"),
		ExpressionAttributeNames: map[string]string{
			"#r": attrRunning,
			"#u": attrUpdated,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":f":   &types.AttributeValueMemberBOOL{Value: false},
			":now": d.stamp(),
		},
	})
	if err != nil {
		return d.fail("release", err)
	}
	return nil
}

// Running reads the record with a strongly consistent read.
func (d *Dynamo) Running(ctx context.Context) (bool, error) {
	ctx, cancel := d.call(ctx)
	defer cancel()
	out, err := d.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(d.Table),
		Key:            d.key(),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return false, d.fail("read", err)
	}
	// Absent, or not a boolean, is not running: nothing here ever writes anything else.
	v, ok := out.Item[attrRunning].(*types.AttributeValueMemberBOOL)
	return ok && v.Value, nil
}
