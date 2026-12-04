// Package config reads the environment Terraform gives each ECS task. One image runs
// three roles, and each role is given (and requires) only what it uses, so a worker never
// holds a credential it does not need.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"lightninginv/internal/catalog"
)

// Roles of the one binary.
const (
	RoleControl  = "control"
	RoleProducer = "producer"
	RoleQuery    = "query"
)

// MinTokenLength is the shortest access, worker or control token accepted.
const MinTokenLength = 24

// DefaultTopic is the topic the demo writes to. Lightning Table topic names allow only
// letters, digits and underscores. tf/confluent.tf names the same topic.
const DefaultTopic = "inventory_positions"

// tableName is what DynamoDB accepts as a table's name.
var tableName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,255}$`)

// audience is what a signed link's audience looks like: the demo's directory name and the
// instance id, joined by a slash.
var audience = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}/[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// MaxMissRatio bounds the share of queries on keys that do not exist.
const MaxMissRatio = 0.2

// Config is everything a task is told at start-up.
type Config struct {
	Role   string
	Listen string

	AWSRegion string
	DemoName  string

	EnvironmentID  string
	KafkaClusterID string
	Topic          string

	KafkaBootstrap  string
	ValueSchemaID   int
	KafkaAPIKey     string
	KafkaAPISecret  string
	LocationsPerSKU int
	MissRatio       float64

	MetricsNamespace string

	// CatalogueTable is the DynamoDB table that keeps the catalogue's state (control only).
	CatalogueTable string

	ControlURL  string
	AccessToken string
	WorkerToken string

	// AccessPublicKey is the public key that verifies Launchpad's signed access links (the base64
	// of a DER SubjectPublicKeyInfo; control only), exactly as given. The empty string is the legacy
	// mode: the link carries the raw access token. Anything else, white space included, is the signed
	// mode, and only signed links open the demo.
	AccessPublicKey string
	// LaunchpadAud is "<demo id>/<instance id>", the audience a signed link must name (control
	// only; required when AccessPublicKey is set).
	LaunchpadAud string
	// ControlToken is the bearer of Launchpad's control hook (POST /control; control only). Its
	// own secret: never the access token or the worker token.
	ControlToken string

	// GlobalAPIKey is the query tasks' key. It is read-only (DeveloperRead).
	GlobalAPIKey    string
	GlobalAPISecret string

	// StatusAPIKey is the control task's Global key for the table's status. It is
	// the status service account's: CloudClusterAdmin on the cluster, though the app only GETs.
	StatusAPIKey    string
	StatusAPISecret string

	// CloudAPIKey is the control task's Cloud key: Confluent's usage metrics, read-only.
	CloudAPIKey    string
	CloudAPISecret string

	// The console's keys are the control task's, for the read-after-write panel (Select,
	// Query, Sell, Stock) that runs inside a request. They belong to the console service
	// account, which no other task uses. The account holds DeveloperWrite and DeveloperRead on
	// the topic and DeveloperRead on Schema Registry, and roles are on the account, not on a
	// key: the Kafka key is used to write and the Global key to look up, but each carries all.
	ConsoleKafkaAPIKey     string
	ConsoleKafkaAPISecret  string
	ConsoleGlobalAPIKey    string
	ConsoleGlobalAPISecret string
}

// LogValue keeps secrets out of logs.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("role", c.Role),
		slog.String("aws_region", c.AWSRegion),
		slog.String("demo", c.DemoName),
		slog.String("environment", c.EnvironmentID),
		slog.String("kafka_cluster", c.KafkaClusterID),
		slog.String("topic", c.Topic),
		slog.String("metrics_namespace", c.MetricsNamespace),
		slog.String("catalogue_table", c.CatalogueTable),
		slog.Bool("signed_links", c.AccessPublicKey != ""),
		slog.String("launchpad_aud", c.LaunchpadAud),
		slog.Int("locations_per_sku", c.LocationsPerSKU),
		slog.Float64("miss_ratio", c.MissRatio),
	)
}

// String redacts secrets so a Config can never leak through %v.
func (c Config) String() string { return fmt.Sprintf("config.Config{%v}", c.LogValue()) }

// GoString redacts secrets for %#v.
func (c Config) GoString() string { return c.String() }

// Load reads the configuration for the role in LIGHTNING_ROLE and reports every problem
// at once, so a task that cannot start says everything that is wrong.
func Load(getenv func(string) string) (Config, error) {
	var problems []string
	role := strings.TrimSpace(getenv("LIGHTNING_ROLE"))
	switch role {
	case RoleControl, RoleProducer, RoleQuery:
	default:
		return Config{}, errors.New("invalid configuration: LIGHTNING_ROLE is not set to control, producer or query")
	}
	is := func(roles ...string) bool {
		for _, r := range roles {
			if r == role {
				return true
			}
		}
		return false
	}
	// req reads a variable the role needs; others are not read at all.
	req := func(name string, roles ...string) string {
		if !is(roles...) {
			return ""
		}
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
	intv := func(name string, def int, roles ...string) int {
		if !is(roles...) {
			return 0
		}
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			problems = append(problems, name+" must be a whole number")
			return def
		}
		return n
	}
	both := []string{RoleProducer, RoleQuery}
	all := []string{RoleControl, RoleProducer, RoleQuery}
	ctlQ := []string{RoleControl, RoleQuery}
	ctlP := []string{RoleControl, RoleProducer}

	c := Config{
		Role:      role,
		AWSRegion: req("LIGHTNING_AWS_REGION", all...),
		DemoName:  req("LIGHTNING_DEMO_NAME", all...),
		Topic:     req("LIGHTNING_TOPIC", all...),
		Listen:    opt("LIGHTNING_LISTEN", ":8080"),

		EnvironmentID:  req("LIGHTNING_ENVIRONMENT_ID", ctlQ...),
		KafkaClusterID: req("LIGHTNING_KAFKA_CLUSTER_ID", ctlQ...),

		// Control writes single positions (the console), so it knows where Kafka is.
		KafkaBootstrap: req("LIGHTNING_KAFKA_BOOTSTRAP", ctlP...),
		KafkaAPIKey:    req("LIGHTNING_KAFKA_API_KEY", RoleProducer),
		KafkaAPISecret: req("LIGHTNING_KAFKA_API_SECRET", RoleProducer),
		ValueSchemaID:  0,
		// Every role knows the catalogue: control checks that a position is in it.
		LocationsPerSKU: intv("LIGHTNING_LOCATIONS_PER_SKU", catalog.DefaultLocationsPerSKU, all...),

		MetricsNamespace: req("LIGHTNING_METRICS_NAMESPACE", ctlQ...),
		// Only control keeps the catalogue's state; the workers are told the size in their plan.
		CatalogueTable: req("LIGHTNING_CATALOGUE_TABLE", RoleControl),

		ControlURL:   req("LIGHTNING_CONTROL_URL", both...),
		AccessToken:  req("LIGHTNING_ACCESS_TOKEN", RoleControl),
		WorkerToken:  req("LIGHTNING_WORKER_TOKEN", all...),
		ControlToken: req("LIGHTNING_CONTROL_TOKEN", RoleControl),

		GlobalAPIKey:    req("LIGHTNING_GLOBAL_API_KEY", RoleQuery),
		GlobalAPISecret: req("LIGHTNING_GLOBAL_API_SECRET", RoleQuery),

		StatusAPIKey:    req("LIGHTNING_STATUS_API_KEY", RoleControl),
		StatusAPISecret: req("LIGHTNING_STATUS_API_SECRET", RoleControl),

		CloudAPIKey:    req("LIGHTNING_CLOUD_API_KEY", RoleControl),
		CloudAPISecret: req("LIGHTNING_CLOUD_API_SECRET", RoleControl),

		ConsoleKafkaAPIKey:     req("LIGHTNING_CONSOLE_KAFKA_API_KEY", RoleControl),
		ConsoleKafkaAPISecret:  req("LIGHTNING_CONSOLE_KAFKA_API_SECRET", RoleControl),
		ConsoleGlobalAPIKey:    req("LIGHTNING_CONSOLE_GLOBAL_API_KEY", RoleControl),
		ConsoleGlobalAPISecret: req("LIGHTNING_CONSOLE_GLOBAL_API_SECRET", RoleControl),
	}
	if is(RoleControl) {
		// Both are read whatever the mode. Only the exact empty string is the legacy mode: the key is
		// kept as it was given, so that a value that is only white space is a key that cannot be used
		// (and stops the task in server.NewLinkVerifier), never "no key".
		c.AccessPublicKey = getenv("LIGHTNING_ACCESS_PUBLIC_KEY")
		c.LaunchpadAud = strings.TrimSpace(getenv("LIGHTNING_LAUNCHPAD_AUD"))
		if c.AccessPublicKey != "" {
			if len(c.AccessPublicKey) > 512 {
				problems = append(problems, "LIGHTNING_ACCESS_PUBLIC_KEY is too long to be a P-256 public key")
			}
			// The key itself is parsed by server.NewLinkVerifier before the task serves anything: a key
			// that does not parse stops the task, and never falls back to the legacy mode.
			switch {
			case c.LaunchpadAud == "":
				problems = append(problems, "LIGHTNING_LAUNCHPAD_AUD must be set when LIGHTNING_ACCESS_PUBLIC_KEY is")
			case !audience.MatchString(c.LaunchpadAud):
				problems = append(problems, "LIGHTNING_LAUNCHPAD_AUD must be <demo id>/<instance id>")
			}
		}
	}
	if is(ctlP...) {
		c.ValueSchemaID = intv("LIGHTNING_VALUE_SCHEMA_ID", 0, ctlP...)
		if c.ValueSchemaID <= 0 {
			problems = append(problems, "LIGHTNING_VALUE_SCHEMA_ID is not set")
		}
	}
	if is(RoleQuery) {
		c.MissRatio = 0.02
		if v := strings.TrimSpace(getenv("LIGHTNING_MISS_RATIO")); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < 0 || f > MaxMissRatio {
				problems = append(problems, fmt.Sprintf("LIGHTNING_MISS_RATIO must be a number from 0 to %v", MaxMissRatio))
			} else {
				c.MissRatio = f
			}
		}
	}
	if is(both...) {
		if err := checkControlURL(c.ControlURL); err != nil {
			problems = append(problems, "LIGHTNING_CONTROL_URL: "+err.Error())
		}
	}
	if _, err := catalog.New(c.LocationsPerSKU); err != nil {
		problems = append(problems, "LIGHTNING_LOCATIONS_PER_SKU: "+err.Error())
	}
	if c.CatalogueTable != "" && !tableName.MatchString(c.CatalogueTable) {
		problems = append(problems, "LIGHTNING_CATALOGUE_TABLE must be 3 to 255 letters, digits, hyphens, underscores or dots")
	}
	for name, tok := range map[string]string{"LIGHTNING_ACCESS_TOKEN": c.AccessToken, "LIGHTNING_WORKER_TOKEN": c.WorkerToken, "LIGHTNING_CONTROL_TOKEN": c.ControlToken} {
		if tok != "" && len(tok) < MinTokenLength {
			problems = append(problems, fmt.Sprintf("%s must be at least %d characters", name, MinTokenLength))
		}
	}
	// The three tokens are three passwords: one shared by two of them would let the holder of one do
	// what the other does. (Only control holds all three.)
	if is(RoleControl) && c.AccessToken != "" && c.WorkerToken != "" && c.ControlToken != "" &&
		(c.AccessToken == c.WorkerToken || c.AccessToken == c.ControlToken || c.WorkerToken == c.ControlToken) {
		problems = append(problems, "LIGHTNING_ACCESS_TOKEN, LIGHTNING_WORKER_TOKEN and LIGHTNING_CONTROL_TOKEN must all differ")
	}
	if len(problems) > 0 {
		return Config{}, errors.New("invalid configuration: " + strings.Join(problems, "; "))
	}
	return c, nil
}

// checkControlURL accepts only an http or https address with a host and nothing else of a
// URL: the workers send their token to it.
func checkControlURL(raw string) error {
	if raw == "" {
		return nil // already reported as not set
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("is not a URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("must start with http:// or https://")
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must be a scheme and a host only")
	}
	return nil
}

// OSEnv is Load's getenv for the real environment.
func OSEnv(name string) string { return os.Getenv(name) }
