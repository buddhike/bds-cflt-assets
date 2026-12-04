// Package server runs the API diagnosis demo as a web service, for the ECS task
// Launchpad deploys: the simulator, the health monitor and the AI report viewer, with a
// browser UI over HTTP. Terraform provisions the Confluent Cloud resources and hands
// them over in environment variables.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// MinTokenLength is the shortest access token accepted.
const MinTokenLength = 24

// DefaultTopic is the topic the simulator writes the gateway logs to. The Flink
// statements in tf/flink read it by this name.
const DefaultTopic = "gateway-logs"

// Config is everything the server is told at start-up.
type Config struct {
	Listen      string
	AccessToken string
	AWSRegion   string

	// DemoName, EnvironmentID and KafkaClusterID say which Confluent Cloud resources the
	// demo runs on, for the page header. They are not secrets.
	DemoName       string
	EnvironmentID  string
	KafkaClusterID string

	KafkaBootstrap          string
	KafkaAPIKey             string
	KafkaAPISecret          string
	SchemaRegistryURL       string
	SchemaRegistryAPIKey    string
	SchemaRegistryAPISecret string

	// Topic is where the gateway logs go.
	Topic string
	// AIReports is whether Terraform deployed an AI agent that writes the reports. Without
	// one the reports tab says so, instead of waiting for reports that will not come.
	AIReports bool

	// AccessPublicKey is the key that verifies signed access links: the base64 of a DER
	// SubjectPublicKeyInfo, a P-256 key. Empty means the legacy link, ?access=<access token>.
	// Set means signed links only, and the raw token is refused. LaunchpadAud is the audience
	// those links must carry, <demo id>/<instance id>.
	AccessPublicKey string
	LaunchpadAud    string

	// StateTable is the DynamoDB table that records whether a simulation is running.
	StateTable string
	// ControlToken is the bearer token of POST /control. It is not the access token.
	ControlToken string

	// FlinkComputePoolID and ResourceNames feed the Resources page. Terraform names them, so
	// the server never rebuilds a name from the pattern Terraform happens to use. ResourceNames
	// maps a ResourceKey to the name of that Terraform resource. Both are optional: the page
	// leaves out what it was not told.
	FlinkComputePoolID string
	ResourceNames      map[string]string

	// Warnings are what LoadConfig found wrong with settings that do not matter enough to stop the
	// task: the Resources page is cosmetic, and a task that holds a billed demo and the control
	// hook must not fail to start over it. The caller logs them. They never hold a value.
	Warnings []string
}

// Signed reports whether access links are signed, and so whether the raw access token
// is refused.
func (c Config) Signed() bool { return c.AccessPublicKey != "" }

// LogValue keeps secrets out of logs.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("listen", c.Listen),
		slog.String("aws_region", c.AWSRegion),
		slog.String("demo", c.DemoName),
		slog.String("environment", c.EnvironmentID),
		slog.String("kafka_cluster", c.KafkaClusterID),
		slog.String("bootstrap", c.KafkaBootstrap),
		slog.String("topic", c.Topic),
		slog.Bool("ai_reports", c.AIReports),
		slog.Bool("signed_links", c.Signed()),
		slog.String("launchpad_aud", c.LaunchpadAud),
		slog.String("state_table", c.StateTable),
	)
}

// String redacts secrets so a Config can never leak through %v.
func (c Config) String() string { return fmt.Sprintf("server.Config{%v}", c.LogValue()) }

// GoString redacts secrets for %#v.
func (c Config) GoString() string { return c.String() }

// LoadConfig reads the configuration from the environment and reports every
// problem at once, so a task that cannot start says everything that is wrong.
func LoadConfig(getenv func(string) string) (Config, error) {
	var problems []string
	req := func(name string) string {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			problems = append(problems, name+" is not set")
		}
		return v
	}
	opt := func(name, def string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			return v
		}
		return def
	}
	flag := func(name string, def bool) bool {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			problems = append(problems, name+" must be true or false")
			return def
		}
		return b
	}

	c := Config{
		Listen:                  opt("APIDIAG_LISTEN", ":8080"),
		AccessToken:             req("APIDIAG_ACCESS_TOKEN"),
		AWSRegion:               req("APIDIAG_AWS_REGION"),
		DemoName:                req("APIDIAG_DEMO_NAME"),
		EnvironmentID:           req("APIDIAG_ENVIRONMENT_ID"),
		KafkaClusterID:          req("APIDIAG_KAFKA_CLUSTER_ID"),
		KafkaBootstrap:          req("APIDIAG_KAFKA_BOOTSTRAP"),
		KafkaAPIKey:             req("APIDIAG_KAFKA_API_KEY"),
		KafkaAPISecret:          req("APIDIAG_KAFKA_API_SECRET"),
		SchemaRegistryURL:       req("APIDIAG_SCHEMA_REGISTRY_URL"),
		SchemaRegistryAPIKey:    req("APIDIAG_SCHEMA_REGISTRY_API_KEY"),
		SchemaRegistryAPISecret: req("APIDIAG_SCHEMA_REGISTRY_API_SECRET"),
		Topic:                   opt("APIDIAG_TOPIC", DefaultTopic),
		AIReports:               flag("APIDIAG_AI_REPORTS", false),
		AccessPublicKey:         opt("APIDIAG_ACCESS_PUBLIC_KEY", ""),
		LaunchpadAud:            opt("APIDIAG_LAUNCHPAD_AUD", ""),
		StateTable:              req("APIDIAG_STATE_TABLE"),
		ControlToken:            req("APIDIAG_CONTROL_TOKEN"),
		FlinkComputePoolID:      opt("APIDIAG_FLINK_COMPUTE_POOL_ID", ""),
	}
	if c.AccessToken != "" && len(c.AccessToken) < MinTokenLength {
		problems = append(problems, fmt.Sprintf("APIDIAG_ACCESS_TOKEN must be at least %d characters", MinTokenLength))
	}
	if c.ControlToken != "" && len(c.ControlToken) < MinTokenLength {
		problems = append(problems, fmt.Sprintf("APIDIAG_CONTROL_TOKEN must be at least %d characters", MinTokenLength))
	}
	if c.ControlToken != "" && c.ControlToken == c.AccessToken {
		problems = append(problems, "APIDIAG_CONTROL_TOKEN must not be the access token")
	}
	// A key that does not parse is a failure to start, never a fall back to the legacy link:
	// that would quietly accept the raw token on a demo that was meant to refuse it.
	if c.AccessPublicKey != "" {
		if _, err := ParseAccessPublicKey(c.AccessPublicKey); err != nil {
			problems = append(problems, "APIDIAG_ACCESS_PUBLIC_KEY is not usable: "+err.Error())
		}
		if !validAudience(c.LaunchpadAud) {
			problems = append(problems, "APIDIAG_LAUNCHPAD_AUD must be <demo id>/<instance id> when APIDIAG_ACCESS_PUBLIC_KEY is set")
		}
	}
	if raw := strings.TrimSpace(getenv("APIDIAG_RESOURCE_NAMES")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &c.ResourceNames); err != nil {
			c.ResourceNames = nil
			c.Warnings = append(c.Warnings, "APIDIAG_RESOURCE_NAMES is not a JSON object of names, so the Resources page lists no Flink statements, connection or artifact")
		}
	}

	if len(problems) > 0 {
		return Config{}, errors.New("invalid configuration: " + strings.Join(problems, "; "))
	}
	return c, nil
}

// OSEnv is LoadConfig's getenv for the real environment.
func OSEnv(name string) string { return os.Getenv(name) }
