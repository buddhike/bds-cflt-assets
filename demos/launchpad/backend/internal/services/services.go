// Package services holds the AWS clients and settings the code needs, built once per container.
package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sns"

	appconfig "launchpad/internal/config"
	"launchpad/internal/db"
	"launchpad/internal/mail"
	"launchpad/internal/metrics"
)

// SyncBudget is how long the API waits for a function it invokes synchronously. API Gateway waits 30 seconds.
const SyncBudget = 15 * time.Second

// KMS is the part of the KMS client the code uses.
type KMS interface {
	Encrypt(ctx context.Context, in *kms.EncryptInput, opts ...func(*kms.Options)) (*kms.EncryptOutput, error)
	Decrypt(ctx context.Context, in *kms.DecryptInput, opts ...func(*kms.Options)) (*kms.DecryptOutput, error)
}

// Signer is the part of the KMS client that handles the asymmetric key that signs access links. The
// API calls Sign, and the runner calls GetPublicKey. Neither can decrypt with it.
type Signer interface {
	Sign(ctx context.Context, in *kms.SignInput, opts ...func(*kms.Options)) (*kms.SignOutput, error)
	GetPublicKey(ctx context.Context, in *kms.GetPublicKeyInput, opts ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error)
}

// Mail sends the emails of the email sign-in. See package mail.
type Mail interface {
	Send(ctx context.Context, msg mail.Message) error
}

// SNS is the part of the SNS client the code uses.
type SNS interface {
	Publish(ctx context.Context, in *sns.PublishInput, opts ...func(*sns.Options)) (*sns.PublishOutput, error)
}

// Secrets is the part of the Secrets Manager client the code uses.
type Secrets interface {
	GetSecretValue(ctx context.Context, in *secretsmanager.GetSecretValueInput, opts ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// Lambda is the part of the Lambda client the code uses.
type Lambda interface {
	// Invoke starts a function. The code uses it with InvocationType Event, and does not wait.
	Invoke(ctx context.Context, in *lambda.InvokeInput, opts ...func(*lambda.Options)) (*lambda.InvokeOutput, error)
	// InvokeSync calls a function and returns what it answered. It gives up after SyncBudget. A function
	// that fails answers with an error that is ErrFunction, and one that does not answer in time with an
	// error that is context.DeadlineExceeded.
	InvokeSync(ctx context.Context, function string, payload []byte) ([]byte, error)
}

// ErrFunction is a function that was called and failed, as opposed to one that could not be called.
// What it printed is not in the error: it can hold anything the function knew.
var ErrFunction = errors.New("the function failed")

// lambdaClient is the real Lambda client with InvokeSync.
type lambdaClient struct{ *lambda.Client }

func (c lambdaClient) InvokeSync(ctx context.Context, function string, payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, SyncBudget)
	defer cancel()
	out, err := c.Invoke(ctx, &lambda.InvokeInput{
		FunctionName:   &function,
		InvocationType: lambdatypes.InvocationTypeRequestResponse,
		Payload:        payload,
	})
	if err != nil {
		return nil, fmt.Errorf("invoke %s: %w", function, err)
	}
	if out.FunctionError != nil {
		return nil, ErrFunction
	}
	return out.Payload, nil
}

// HTTP sends outbound requests. *http.Client is one. Tests replace it.
type HTTP interface {
	Do(req *http.Request) (*http.Response, error)
}

// Services is everything a request needs.
type Services struct {
	Settings appconfig.Settings
	DB       db.DB
	KMS      KMS
	Signer   Signer
	Mail     Mail
	SNS      SNS
	Secrets  Secrets
	Lambda   Lambda
	HTTP     HTTP
	Metrics  *metrics.Emitter
	Log      *slog.Logger
	// Now is the time in seconds since the epoch. Tests move it.
	Now func() int64
}

// FromEnv builds the services for a Lambda function from its environment.
func FromEnv(ctx context.Context) (*Services, error) {
	settings, err := appconfig.FromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(settings.Region))
	if err != nil {
		return nil, fmt.Errorf("load AWS configuration: %w", err)
	}
	keys := kms.NewFromConfig(cfg)
	secrets := secretsmanager.NewFromConfig(cfg)
	return &Services{
		Settings: settings,
		DB:       db.NewDynamo(dynamodb.NewFromConfig(cfg), settings.TableName),
		KMS:      keys,
		Signer:   keys,
		Mail:     &mail.Sender{Secrets: secrets, SecretID: settings.SMTPSecret, Host: settings.SMTPHost, Port: settings.SMTPPort},
		SNS:      sns.NewFromConfig(cfg),
		Secrets:  secrets,
		Lambda:   lambdaClient{lambda.NewFromConfig(cfg)},
		HTTP:     &http.Client{},
		Metrics:  &metrics.Emitter{Out: os.Stdout, Now: time.Now},
		Log:      slog.New(slog.NewJSONHandler(os.Stdout, nil)),
		Now:      func() int64 { return time.Now().Unix() },
	}, nil
}
