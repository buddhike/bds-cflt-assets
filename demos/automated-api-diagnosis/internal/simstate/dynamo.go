package simstate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// API is the part of the DynamoDB client the store uses: one call. The task's role allows
// GetItem, PutItem and UpdateItem on the table (tf/ecs.tf); the store needs only this one.
type API interface {
	UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

// DefaultTimeout is how long one call to DynamoDB may take.
const DefaultTimeout = 5 * time.Second

// ItemID is the value of the one item's key. The task role's policy (tf/ecs.tf) allows this key and
// no other with dynamodb:LeadingKeys, so the credential can touch that item and nothing else in the
// table. contract_test.go keeps the two the same.
const ItemID = "simulation"

// The table has one string partition key, id, and holds the one item.
const (
	attrID      = "id"
	attrRunning = "running"
	attrUpdated = "updatedAt"
)

// Dynamo is a Store in a DynamoDB table whose partition key is the string id.
type Dynamo struct {
	API   API
	Table string
	// Timeout bounds each call. DefaultTimeout when zero.
	Timeout time.Duration
	// Now is the clock of updatedAt. time.Now when nil.
	Now func() time.Time
}

func (d *Dynamo) timeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return DefaultTimeout
}

func (d *Dynamo) stamp() types.AttributeValue {
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	return &types.AttributeValueMemberS{Value: now().UTC().Format(time.RFC3339)}
}

func (d *Dynamo) key() map[string]types.AttributeValue {
	return map[string]types.AttributeValue{attrID: &types.AttributeValueMemberS{Value: ItemID}}
}

// Claim is a conditional write: running is set to true only where it is absent or false.
// DynamoDB decides between concurrent callers, so exactly one wins.
func (d *Dynamo) Claim(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	_, err := d.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           aws.String(d.Table),
		Key:                 d.key(),
		UpdateExpression:    aws.String("SET #r = :on, #u = :now"),
		ConditionExpression: aws.String("attribute_not_exists(#r) OR #r = :off"),
		ExpressionAttributeNames: map[string]string{
			"#r": attrRunning,
			"#u": attrUpdated,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":on":  &types.AttributeValueMemberBOOL{Value: true},
			":off": &types.AttributeValueMemberBOOL{Value: false},
			":now": d.stamp(),
		},
	})
	var lost *types.ConditionalCheckFailedException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &lost):
		return false, nil
	default:
		return false, fmt.Errorf("claiming the simulation: %w", err)
	}
}

// Release records "stopped".
func (d *Dynamo) Release(ctx context.Context) error {
	_, err := d.stop(ctx, types.ReturnValueNone)
	if err != nil {
		return fmt.Errorf("releasing the simulation: %w", err)
	}
	return nil
}

// Reset records "stopped" and says whether the table held "running".
func (d *Dynamo) Reset(ctx context.Context) (bool, error) {
	out, err := d.stop(ctx, types.ReturnValueUpdatedOld)
	if err != nil {
		return false, fmt.Errorf("resetting the simulation's state: %w", err)
	}
	was, ok := out.Attributes[attrRunning].(*types.AttributeValueMemberBOOL)
	return ok && was.Value, nil
}

func (d *Dynamo) stop(ctx context.Context, ret types.ReturnValue) (*dynamodb.UpdateItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout())
	defer cancel()
	return d.API.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(d.Table),
		Key:              d.key(),
		UpdateExpression: aws.String("SET #r = :off, #u = :now"),
		ExpressionAttributeNames: map[string]string{
			"#r": attrRunning,
			"#u": attrUpdated,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":off": &types.AttributeValueMemberBOOL{Value: false},
			":now": d.stamp(),
		},
		ReturnValues: ret,
	})
}
