package simstate

import (
	"context"
	"errors"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Statuses of the Initialise step's claim. An absent record is "not initialised".
const (
	// InitLoading means a load was started. The task that started it may have ended since.
	InitLoading = "loading"
	// InitStopped means a load ended before it finished (a stop, an error or a restart), and
	// can be resumed from the months it wrote.
	InitStopped = "stopped"
	// InitDone means the history is written. It is final for the database it names.
	InitDone = "done"
)

// InitRecord is what the one item says about the Initialise step. It rides on the item the
// simulator's claim uses, in attributes of its own (they all begin with init_), so it needs no
// table and no permission the role does not have: the same GetItem and UpdateItem.
type InitRecord struct {
	// Status is "" (not initialised), InitLoading, InitStopped or InitDone.
	Status string
	// Generation is the ECS task whose MySQL the history went into. MySQL's data lives and dies
	// with its task, so a record of another generation names a database that is gone, and
	// counts as not initialised.
	Generation string
	// Start is the simulator's start date (2006-01-02), fixed at the first claim: the history
	// ends the day before, however much later it is resumed.
	Start string
	// Seed is the generator's seed, fixed with it, so a resumed load writes the rows it would have.
	Seed uint64
	// Months is how many months are written, and Rows how many rows that is.
	Months int
	Rows   int64
	// ElapsedMs is the time spent loading, over every run of it that was.
	ElapsedMs int64
	// Run names the load that owns the claim: every press that starts a load gives it a new one,
	// and every write of the load is conditional on it, so a load that was superseded (a goroutine
	// that outlived its stop, or a task's leftover) cannot overwrite the one that follows. A record
	// from before the field has none, which is the empty name.
	Run string
}

// Usable reports whether the record belongs to the database of generation: a record of an
// earlier task is as good as none.
func (r InitRecord) Usable(generation string) bool {
	return r.Status != "" && r.Generation == generation
}

// InitStore is the Initialise step's claim. Dynamo and Memory both keep it.
type InitStore interface {
	// InitRecord reads the claim, with a strongly consistent read. A table that has never been
	// written gives the zero record.
	InitRecord(ctx context.Context) (InitRecord, error)
	// SetInit replaces the claim with next, if it is still what expect says (the same status,
	// generation and run; the zero record for none), in one conditional write, and says whether it did.
	// A lost write is not an error. An error means the store could not be reached.
	SetInit(ctx context.Context, expect, next InitRecord) (bool, error)
}

const (
	attrInitStatus  = "init_status"
	attrInitGen     = "init_gen"
	attrInitRun     = "init_run"
	attrInitStart   = "init_start"
	attrInitSeed    = "init_seed"
	attrInitMonths  = "init_months"
	attrInitRows    = "init_rows"
	attrInitElapsed = "init_elapsed_ms"
	attrInitUpdated = "init_updated"
)

func numberAttr(n int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(n, 10)}
}

// InitRecord implements InitStore.
func (d *Dynamo) InitRecord(ctx context.Context) (InitRecord, error) {
	ctx, cancel := d.call(ctx)
	defer cancel()
	out, err := d.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(d.Table),
		Key:            d.key(),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return InitRecord{}, d.fail("read the initialise record", err)
	}
	str := func(name string) string {
		v, _ := out.Item[name].(*types.AttributeValueMemberS)
		if v == nil {
			return ""
		}
		return v.Value
	}
	num := func(name string) int64 {
		v, _ := out.Item[name].(*types.AttributeValueMemberN)
		if v == nil {
			return 0
		}
		n, _ := strconv.ParseInt(v.Value, 10, 64)
		return n
	}
	seed, _ := strconv.ParseUint(str(attrInitSeed), 10, 64)
	return InitRecord{
		Status: str(attrInitStatus), Generation: str(attrInitGen), Start: str(attrInitStart), Seed: seed,
		Months: int(num(attrInitMonths)), Rows: num(attrInitRows), ElapsedMs: num(attrInitElapsed), Run: str(attrInitRun),
	}, nil
}

// SetInit implements InitStore.
func (d *Dynamo) SetInit(ctx context.Context, expect, next InitRecord) (bool, error) {
	ctx, cancel := d.call(ctx)
	defer cancel()
	in := &dynamodb.UpdateItemInput{
		TableName:        aws.String(d.Table),
		Key:              d.key(),
		UpdateExpression: aws.String("SET #s = :s, #g = :g, #st = :st, #se = :se, #m = :m, #r = :r, #e = :e, #rn = :rn, #u = :now"),
		ExpressionAttributeNames: map[string]string{
			"#s": attrInitStatus, "#g": attrInitGen, "#st": attrInitStart, "#se": attrInitSeed,
			"#m": attrInitMonths, "#r": attrInitRows, "#e": attrInitElapsed, "#rn": attrInitRun, "#u": attrInitUpdated,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":s":   &types.AttributeValueMemberS{Value: next.Status},
			":g":   &types.AttributeValueMemberS{Value: next.Generation},
			":st":  &types.AttributeValueMemberS{Value: next.Start},
			":se":  &types.AttributeValueMemberS{Value: strconv.FormatUint(next.Seed, 10)},
			":m":   numberAttr(int64(next.Months)),
			":r":   numberAttr(next.Rows),
			":e":   numberAttr(next.ElapsedMs),
			":rn":  &types.AttributeValueMemberS{Value: next.Run},
			":now": d.stamp(),
		},
	}
	if expect.Status == "" {
		// None is an item without the attribute, or one a release wrote back as the empty status: a claim
		// that was given back before its load began is as good as never made.
		in.ConditionExpression = aws.String("attribute_not_exists(#s) OR #s = :none")
		in.ExpressionAttributeValues[":none"] = &types.AttributeValueMemberS{Value: ""}
	} else {
		// A record with no init_run (from before the field) is owned by the empty name.
		in.ConditionExpression = aws.String("#s = :es AND #g = :eg AND (attribute_not_exists(#rn) OR #rn = :er)")
		in.ExpressionAttributeValues[":er"] = &types.AttributeValueMemberS{Value: expect.Run}
		in.ExpressionAttributeValues[":es"] = &types.AttributeValueMemberS{Value: expect.Status}
		in.ExpressionAttributeValues[":eg"] = &types.AttributeValueMemberS{Value: expect.Generation}
	}
	_, err := d.API.UpdateItem(ctx, in)
	var lost *types.ConditionalCheckFailedException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &lost):
		return false, nil
	}
	return false, d.fail("write the initialise record", err)
}

// InitRecord implements InitStore.
func (m *Memory) InitRecord(context.Context) (InitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.init, m.Err
}

// SetInit implements InitStore.
func (m *Memory) SetInit(_ context.Context, expect, next InitRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return false, m.Err
	}
	if m.init.Status != expect.Status || (expect.Status != "" && (m.init.Generation != expect.Generation || m.init.Run != expect.Run)) {
		return false, nil
	}
	m.init = next
	return true, nil
}

// SetInitRecord puts the claim in a state, as a task that ended mid-load would have left it.
func (m *Memory) SetInitRecord(r InitRecord) {
	m.mu.Lock()
	m.init = r
	m.mu.Unlock()
}
