package simstate

import (
	"context"
	"errors"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Statuses of the "Normal day?" scenario's claim. An absent record is "never run".
const (
	// ScenarioRunning means a scenario was started. The task that started it may have ended since.
	ScenarioRunning = "running"
	// ScenarioStopped means the last scenario ended, stopped or finished. Its day stays in the record,
	// so the next one plays the following Tuesday.
	ScenarioStopped = "stopped"
)

// ScenarioRecord is what the one item says about the scenario. Like the Initialise claim it rides on
// the simulation's item, in attributes of its own (they all begin with scn_), so it needs no table and
// no permission the role does not have: the same GetItem and UpdateItem.
type ScenarioRecord struct {
	// Status is "" (never run), ScenarioRunning or ScenarioStopped.
	Status string
	// Generation is the ECS task whose MySQL holds the scenario's rows. A record of another
	// generation names a database that is gone, and counts as none.
	Generation string
	// Run names the scenario that owns the claim: every start gives it a new one and every write is
	// conditional on it, so a scenario that was superseded cannot overwrite the next.
	Run string
	// Day is the Tuesday played (2006-01-02), kept when it ends.
	Day string
	// Fail is whether the demo practice's 08:00 reminder service fails.
	Fail bool
	// Speed is the scenario clock's speed, in scenario minutes per minute of wall time.
	Speed float64
	// StartedMs is the wall time the scenario clock started at 07:30, in Unix milliseconds.
	StartedMs int64
}

// Usable reports whether the record belongs to the database of generation.
func (r ScenarioRecord) Usable(generation string) bool {
	return r.Status != "" && r.Generation == generation
}

// ScenarioStore is the scenario's claim. Dynamo and Memory both keep it.
type ScenarioStore interface {
	// ScenarioRecord reads the claim with a strongly consistent read. A table that has never
	// been written gives the zero record.
	ScenarioRecord(ctx context.Context) (ScenarioRecord, error)
	// SetScenario replaces the claim with next, if it is still what expect says (the same status,
	// generation and run; the zero record for none), in one conditional write, and says whether it did.
	// A lost write is not an error. An error means the store could not be reached.
	SetScenario(ctx context.Context, expect, next ScenarioRecord) (bool, error)
}

const (
	attrScnStatus  = "scn_status"
	attrScnGen     = "scn_gen"
	attrScnRun     = "scn_run"
	attrScnDay     = "scn_day"
	attrScnFail    = "scn_fail"
	attrScnSpeed   = "scn_speed"
	attrScnStarted = "scn_started_ms"
	attrScnUpdated = "scn_updated"
)

// ScenarioRecord implements ScenarioStore.
func (d *Dynamo) ScenarioRecord(ctx context.Context) (ScenarioRecord, error) {
	ctx, cancel := d.call(ctx)
	defer cancel()
	out, err := d.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(d.Table),
		Key:            d.key(),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return ScenarioRecord{}, d.fail("read the scenario record", err)
	}
	str := func(name string) string {
		v, _ := out.Item[name].(*types.AttributeValueMemberS)
		if v == nil {
			return ""
		}
		return v.Value
	}
	num := func(name string) string {
		v, _ := out.Item[name].(*types.AttributeValueMemberN)
		if v == nil {
			return ""
		}
		return v.Value
	}
	fail, _ := out.Item[attrScnFail].(*types.AttributeValueMemberBOOL)
	speed, _ := strconv.ParseFloat(num(attrScnSpeed), 64)
	started, _ := strconv.ParseInt(num(attrScnStarted), 10, 64)
	return ScenarioRecord{
		Status: str(attrScnStatus), Generation: str(attrScnGen), Run: str(attrScnRun), Day: str(attrScnDay),
		Fail: fail != nil && fail.Value, Speed: speed, StartedMs: started,
	}, nil
}

// SetScenario implements ScenarioStore.
func (d *Dynamo) SetScenario(ctx context.Context, expect, next ScenarioRecord) (bool, error) {
	ctx, cancel := d.call(ctx)
	defer cancel()
	in := &dynamodb.UpdateItemInput{
		TableName:        aws.String(d.Table),
		Key:              d.key(),
		UpdateExpression: aws.String("SET #s = :s, #g = :g, #rn = :rn, #d = :d, #f = :f, #sp = :sp, #st = :st, #u = :now"),
		ExpressionAttributeNames: map[string]string{
			"#s": attrScnStatus, "#g": attrScnGen, "#rn": attrScnRun, "#d": attrScnDay, "#f": attrScnFail,
			"#sp": attrScnSpeed, "#st": attrScnStarted, "#u": attrScnUpdated,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":s":   &types.AttributeValueMemberS{Value: next.Status},
			":g":   &types.AttributeValueMemberS{Value: next.Generation},
			":rn":  &types.AttributeValueMemberS{Value: next.Run},
			":d":   &types.AttributeValueMemberS{Value: next.Day},
			":f":   &types.AttributeValueMemberBOOL{Value: next.Fail},
			":sp":  &types.AttributeValueMemberN{Value: strconv.FormatFloat(next.Speed, 'f', -1, 64)},
			":st":  numberAttr(next.StartedMs),
			":now": d.stamp(),
		},
	}
	if expect.Status == "" {
		in.ConditionExpression = aws.String("attribute_not_exists(#s)")
	} else {
		in.ConditionExpression = aws.String("#s = :es AND #g = :eg AND #rn = :er")
		in.ExpressionAttributeValues[":es"] = &types.AttributeValueMemberS{Value: expect.Status}
		in.ExpressionAttributeValues[":eg"] = &types.AttributeValueMemberS{Value: expect.Generation}
		in.ExpressionAttributeValues[":er"] = &types.AttributeValueMemberS{Value: expect.Run}
	}
	_, err := d.API.UpdateItem(ctx, in)
	var lost *types.ConditionalCheckFailedException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &lost):
		return false, nil
	}
	return false, d.fail("write the scenario record", err)
}

// ScenarioRecord implements ScenarioStore.
func (m *Memory) ScenarioRecord(context.Context) (ScenarioRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scn, m.Err
}

// SetScenario implements ScenarioStore.
func (m *Memory) SetScenario(_ context.Context, expect, next ScenarioRecord) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return false, m.Err
	}
	if m.scn.Status != expect.Status || (expect.Status != "" && (m.scn.Generation != expect.Generation || m.scn.Run != expect.Run)) {
		return false, nil
	}
	m.scn = next
	return true, nil
}

// SetScenarioRecord puts the claim in a state, as a task that ended mid-scenario would have left it.
func (m *Memory) SetScenarioRecord(r ScenarioRecord) {
	m.mu.Lock()
	m.scn = r
	m.mu.Unlock()
}
