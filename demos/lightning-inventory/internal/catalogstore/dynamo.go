package catalogstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// API is the part of the DynamoDB client the store uses: one item read and one written, and
// nothing else (the control task's role allows exactly these two).
type API interface {
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
}

// DefaultTimeout is how long one call to DynamoDB may take.
const DefaultTimeout = 5 * time.Second

// itemID is the one item's key. The table has a single partition key, id, and only this item.
const itemID = "catalogue"

// schemaVersion is written with the item so a later layout can tell what it reads.
const schemaVersion = 1

// Attribute names.
const (
	attrID         = "id"
	attrVersion    = "version"
	attrSKUs       = "skus"
	attrLocations  = "locations"
	attrLocked     = "size_locked"
	attrEpoch      = "epoch"
	attrActive     = "active"
	attrShardsDone = "shards_done"
	attrLoaded     = "loaded"
	attrErrors     = "errors"
	attrStarted    = "started"
	attrUpdated    = "updated"
)

// Dynamo is a Store in a DynamoDB table with a string partition key named id.
type Dynamo struct {
	API   API
	Table string
	// Timeout bounds each call; DefaultTimeout when zero.
	Timeout time.Duration
	// Now is the clock for the item's updated attribute; time.Now when nil.
	Now func() time.Time
}

func (d *Dynamo) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return DefaultTimeout
}

// Load reads the record, with a strongly consistent read: a restart right after a write must
// see it.
func (d *Dynamo) Load(ctx context.Context) (Record, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	out, err := d.API.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(d.Table),
		Key:            map[string]types.AttributeValue{attrID: &types.AttributeValueMemberS{Value: itemID}},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return Record{}, false, fmt.Errorf("could not read the catalogue's state: %w", err)
	}
	if len(out.Item) == 0 {
		return Record{}, false, nil
	}
	r, err := decode(out.Item)
	if err != nil {
		return Record{}, false, fmt.Errorf("%w: %v", ErrNotUsable, err)
	}
	return r, true, nil
}

// Save writes the record, replacing the item.
func (d *Dynamo) Save(ctx context.Context, r Record) error {
	if err := r.Validate(); err != nil {
		// A bug in the caller, not something to send to DynamoDB.
		return fmt.Errorf("the catalogue's state is not valid: %w", err)
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	if _, err := d.API.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(d.Table), Item: encode(r, now())}); err != nil {
		return fmt.Errorf("could not save the catalogue's state: %w", err)
	}
	return nil
}

func num(n int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(n, 10)}
}

func encode(r Record, now time.Time) map[string]types.AttributeValue {
	item := map[string]types.AttributeValue{
		attrID:        &types.AttributeValueMemberS{Value: itemID},
		attrVersion:   num(schemaVersion),
		attrSKUs:      num(int64(r.SKUs)),
		attrLocations: num(int64(r.Locations)),
		attrLocked:    &types.AttributeValueMemberBOOL{Value: r.SizeLocked},
		attrEpoch:     num(int64(r.Epoch)),
		attrActive:    &types.AttributeValueMemberBOOL{Value: r.Active},
		attrLoaded:    num(r.Loaded),
		attrErrors:    num(r.Errors),
		attrUpdated:   &types.AttributeValueMemberS{Value: now.UTC().Format(time.RFC3339)},
	}
	// DynamoDB refuses an empty set, so no shard done is no attribute.
	if done := r.Normalised().ShardsDone; len(done) > 0 {
		ns := make([]string, len(done))
		for i, s := range done {
			ns[i] = strconv.Itoa(s)
		}
		item[attrShardsDone] = &types.AttributeValueMemberNS{Value: ns}
	}
	if !r.Started.IsZero() {
		item[attrStarted] = &types.AttributeValueMemberS{Value: r.Started.UTC().Format(time.RFC3339Nano)}
	}
	return item
}

// decode reads an item back into a Record. Every problem it finds is reported, in one line.
func decode(item map[string]types.AttributeValue) (Record, error) {
	var r Record
	var problems []string
	problem := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	intOf := func(name string) int64 {
		v, ok := item[name].(*types.AttributeValueMemberN)
		if !ok {
			problem("%s is missing or not a number", name)
			return 0
		}
		n, err := strconv.ParseInt(v.Value, 10, 64)
		if err != nil {
			problem("%s is not a whole number", name)
		}
		return n
	}
	boolOf := func(name string) bool {
		v, ok := item[name].(*types.AttributeValueMemberBOOL)
		if !ok {
			problem("%s is missing or not a boolean", name)
		}
		return ok && v.Value
	}
	if v := intOf(attrVersion); v != schemaVersion {
		return Record{}, fmt.Errorf("the item is of layout %d, this task reads %d", v, schemaVersion)
	}
	r.SKUs, r.Locations = int(intOf(attrSKUs)), int(intOf(attrLocations))
	r.SizeLocked = boolOf(attrLocked)
	r.Epoch = int(intOf(attrEpoch))
	r.Active = boolOf(attrActive)
	r.Loaded, r.Errors = intOf(attrLoaded), intOf(attrErrors)
	if v, ok := item[attrShardsDone]; ok {
		ns, isSet := v.(*types.AttributeValueMemberNS)
		if !isSet {
			problem("%s is not a number set", attrShardsDone)
		} else {
			for _, s := range ns.Value {
				n, err := strconv.Atoi(s)
				if err != nil {
					problem("%s holds %q", attrShardsDone, s)
					continue
				}
				r.ShardsDone = append(r.ShardsDone, n)
			}
			sort.Ints(r.ShardsDone)
		}
	}
	if v, ok := item[attrStarted]; ok {
		s, isStr := v.(*types.AttributeValueMemberS)
		if !isStr {
			problem("%s is not a string", attrStarted)
		} else if t, err := time.Parse(time.RFC3339Nano, s.Value); err != nil {
			problem("%s is not a time", attrStarted)
		} else {
			r.Started = t
		}
	}
	if len(problems) > 0 {
		return Record{}, errors.New(strings.Join(problems, "; "))
	}
	if err := r.Validate(); err != nil {
		return Record{}, err
	}
	return r, nil
}
