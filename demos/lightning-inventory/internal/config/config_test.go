package config

import (
	"fmt"
	"strings"
	"testing"
)

const tok = "0123456789012345678901234567890123"

func env(role string, extra map[string]string) func(string) string {
	base := map[string]string{
		"LIGHTNING_ROLE": role, "LIGHTNING_AWS_REGION": "us-east-1", "LIGHTNING_DEMO_NAME": "d-1",
		"LIGHTNING_TOPIC": "inventory_positions", "LIGHTNING_WORKER_TOKEN": "worker-token-worker-token-1234",
		"LIGHTNING_ENVIRONMENT_ID": "env-1", "LIGHTNING_KAFKA_CLUSTER_ID": "lkc-1",
		"LIGHTNING_METRICS_NAMESPACE": "LightningInventory/d-1", "LIGHTNING_CATALOGUE_TABLE": "d-1-catalogue",
		"LIGHTNING_GLOBAL_API_KEY": "k", "LIGHTNING_GLOBAL_API_SECRET": "s",
		"LIGHTNING_ACCESS_TOKEN": tok, "LIGHTNING_CONTROL_TOKEN": "control-token-control-token-1234", "LIGHTNING_STATUS_API_KEY": "st", "LIGHTNING_STATUS_API_SECRET": "sts", "LIGHTNING_CLOUD_API_KEY": "m", "LIGHTNING_CLOUD_API_SECRET": "ms",
		"LIGHTNING_KAFKA_BOOTSTRAP": "b:9092", "LIGHTNING_KAFKA_API_KEY": "k", "LIGHTNING_KAFKA_API_SECRET": "s",
		"LIGHTNING_VALUE_SCHEMA_ID": "100001", "LIGHTNING_CONTROL_URL": "http://alb",
		"LIGHTNING_CONSOLE_KAFKA_API_KEY": "ck", "LIGHTNING_CONSOLE_KAFKA_API_SECRET": "cks",
		"LIGHTNING_CONSOLE_GLOBAL_API_KEY": "cg", "LIGHTNING_CONSOLE_GLOBAL_API_SECRET": "cgs",
	}
	for k, v := range extra {
		base[k] = v
	}
	return func(n string) string { return base[n] }
}

func TestEachRole(t *testing.T) {
	for _, r := range []string{RoleControl, RoleProducer, RoleQuery} {
		c, err := Load(env(r, nil))
		if err != nil {
			t.Fatalf("%s: %v", r, err)
		}
		if c.Role != r {
			t.Fatal("role")
		}
	}
}

func TestRoleDoesNotReadOthersSecrets(t *testing.T) {
	noConsole := func(c Config) bool {
		return c.ConsoleKafkaAPIKey == "" && c.ConsoleKafkaAPISecret == "" && c.ConsoleGlobalAPIKey == "" && c.ConsoleGlobalAPISecret == ""
	}
	c, _ := Load(env(RoleProducer, nil))
	if c.GlobalAPIKey != "" || c.StatusAPIKey != "" || c.StatusAPISecret != "" || c.CloudAPIKey != "" || c.AccessToken != "" || !noConsole(c) {
		t.Fatal("a producer must not hold the Global key, the status key, the Cloud key, the console's keys or the access token")
	}
	c, _ = Load(env(RoleQuery, nil))
	if c.KafkaAPIKey != "" || c.AccessToken != "" || c.StatusAPIKey != "" || c.StatusAPISecret != "" || c.CloudAPIKey != "" || !noConsole(c) {
		t.Fatal("a query worker must not hold the Kafka key, the status key, the Cloud key, the console's keys or the access token")
	}
	c, _ = Load(env(RoleControl, nil))
	if c.GlobalAPIKey != "" || c.KafkaAPIKey != "" || c.StatusAPIKey == "" || c.StatusAPISecret == "" || c.CloudAPIKey == "" {
		t.Fatal("the control task holds the status key (CloudClusterAdmin; the app only GETs) and the read-only Cloud key, not the producers' Kafka key or the query Global key")
	}
	if c.ConsoleKafkaAPIKey != "ck" || c.ConsoleKafkaAPISecret != "cks" || c.ConsoleGlobalAPIKey != "cg" || c.ConsoleGlobalAPISecret != "cgs" {
		t.Fatal("the control task holds the console's Kafka and Global keys")
	}
	if c.KafkaBootstrap != "b:9092" || c.ValueSchemaID != 100001 || c.LocationsPerSKU != 10 {
		t.Fatalf("the control task writes records and checks the catalogue: %+v", c)
	}
}

func TestProblemsAreAllReported(t *testing.T) {
	_, err := Load(func(n string) string {
		if n == "LIGHTNING_ROLE" {
			return RoleProducer
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "LIGHTNING_KAFKA_BOOTSTRAP is not set") || !strings.Contains(err.Error(), "LIGHTNING_VALUE_SCHEMA_ID is not set") {
		t.Fatalf("got %v", err)
	}
	if _, err := Load(func(string) string { return "" }); err == nil {
		t.Fatal("no role accepted")
	}
}

func TestControlNeedsTheStatusKey(t *testing.T) {
	_, err := Load(env(RoleControl, map[string]string{"LIGHTNING_STATUS_API_KEY": "", "LIGHTNING_STATUS_API_SECRET": ""}))
	if err == nil || !strings.Contains(err.Error(), "LIGHTNING_STATUS_API_KEY is not set") || !strings.Contains(err.Error(), "LIGHTNING_STATUS_API_SECRET is not set") {
		t.Fatalf("got %v", err)
	}
}

func TestControlNeedsWhatTheConsoleUses(t *testing.T) {
	_, err := Load(env(RoleControl, map[string]string{
		"LIGHTNING_CONSOLE_KAFKA_API_KEY": "", "LIGHTNING_CONSOLE_KAFKA_API_SECRET": "",
		"LIGHTNING_CONSOLE_GLOBAL_API_KEY": "", "LIGHTNING_CONSOLE_GLOBAL_API_SECRET": "",
		"LIGHTNING_KAFKA_BOOTSTRAP": "", "LIGHTNING_VALUE_SCHEMA_ID": "",
	}))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, name := range []string{
		"LIGHTNING_CONSOLE_KAFKA_API_KEY", "LIGHTNING_CONSOLE_KAFKA_API_SECRET",
		"LIGHTNING_CONSOLE_GLOBAL_API_KEY", "LIGHTNING_CONSOLE_GLOBAL_API_SECRET",
		"LIGHTNING_KAFKA_BOOTSTRAP", "LIGHTNING_VALUE_SCHEMA_ID",
	} {
		if !strings.Contains(err.Error(), name+" is not set") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// the workers are not asked for the console's keys
	for _, role := range []string{RoleProducer, RoleQuery} {
		if _, err := Load(env(role, map[string]string{"LIGHTNING_CONSOLE_KAFKA_API_KEY": ""})); err != nil {
			t.Errorf("%s: %v", role, err)
		}
	}
}

// The catalogue is the same on every task: control reads the density too, and refuses one the
// catalogue cannot have.
func TestControlKnowsTheCatalogue(t *testing.T) {
	c, err := Load(env(RoleControl, map[string]string{"LIGHTNING_LOCATIONS_PER_SKU": "25"}))
	if err != nil || c.LocationsPerSKU != 25 {
		t.Fatalf("%v %+v", err, c)
	}
	for _, v := range []string{"0", "101", "x"} {
		if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_LOCATIONS_PER_SKU": v})); err == nil {
			t.Errorf("a density of %q accepted", v)
		}
	}
}

func TestBounds(t *testing.T) {
	for name, extra := range map[string]map[string]string{
		"miss":    {"LIGHTNING_MISS_RATIO": "0.5"},
		"density": {"LIGHTNING_LOCATIONS_PER_SKU": "1000"},
		"token":   {"LIGHTNING_WORKER_TOKEN": "short"},
		"scheme":  {"LIGHTNING_CONTROL_URL": "ftp://alb"},
		"nohost":  {"LIGHTNING_CONTROL_URL": "http://"},
		"userinf": {"LIGHTNING_CONTROL_URL": "http://u:p@alb"},
		"path":    {"LIGHTNING_CONTROL_URL": "http://alb/internal"},
	} {
		if _, err := Load(env(RoleQuery, extra)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestRedaction(t *testing.T) {
	c, _ := Load(env(RoleControl, map[string]string{
		"LIGHTNING_CLOUD_API_SECRET": "supersecretvalue", "LIGHTNING_STATUS_API_SECRET": "statussecretvalue",
		"LIGHTNING_CONSOLE_KAFKA_API_SECRET": "consolekafkasecret", "LIGHTNING_CONSOLE_GLOBAL_API_SECRET": "consoleglobalsecret",
		"LIGHTNING_CONSOLE_KAFKA_API_KEY": "consolekafkakey", "LIGHTNING_CONSOLE_GLOBAL_API_KEY": "consoleglobalkey",
	}))
	for _, s := range []string{fmt.Sprint(c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c)} {
		if strings.Contains(s, "supersecretvalue") || strings.Contains(s, "statussecretvalue") || strings.Contains(s, tok) ||
			strings.Contains(s, "consolekafka") || strings.Contains(s, "consoleglobal") {
			t.Fatalf("secret leaked: %s", s)
		}
	}
}

// Only control keeps the catalogue's state, so only control is given (and requires) its table.
func TestOnlyControlKnowsTheCatalogueTable(t *testing.T) {
	c, err := Load(env(RoleControl, nil))
	if err != nil || c.CatalogueTable != "d-1-catalogue" {
		t.Fatalf("%q, %v", c.CatalogueTable, err)
	}
	for _, r := range []string{RoleProducer, RoleQuery} {
		c, err := Load(env(r, nil))
		if err != nil || c.CatalogueTable != "" {
			t.Errorf("%s holds the table %q (%v): it is told the catalogue's size in its plan", r, c.CatalogueTable, err)
		}
	}
	if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_CATALOGUE_TABLE": ""})); err == nil || !strings.Contains(err.Error(), "LIGHTNING_CATALOGUE_TABLE is not set") {
		t.Errorf("control started without a table: %v", err)
	}
	for _, name := range []string{"ab", "has space", "a/b/c", "table;drop", strings.Repeat("a", 256), "naïve-table"} {
		if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_CATALOGUE_TABLE": name})); err == nil {
			t.Errorf("the table name %q was accepted", name)
		}
	}
	for _, name := range []string{"abc", "lightning-inventory-ab12cd-catalogue", "a_b.c-d", strings.Repeat("a", 255)} {
		if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_CATALOGUE_TABLE": name})); err != nil {
			t.Errorf("the table name %q was refused: %v", name, err)
		}
	}
}

// The control hook's token is its own secret, held by control only: the workers are not given it
// and are not asked for it, and it is held to the length of the other tokens.
func TestOnlyControlKnowsTheControlToken(t *testing.T) {
	c, err := Load(env(RoleControl, nil))
	if err != nil || c.ControlToken != "control-token-control-token-1234" {
		t.Fatalf("%q, %v", c.ControlToken, err)
	}
	if c.ControlToken == c.AccessToken || c.ControlToken == c.WorkerToken {
		t.Error("the control token is another token")
	}
	for _, r := range []string{RoleProducer, RoleQuery} {
		c, err := Load(env(r, nil))
		if err != nil || c.ControlToken != "" {
			t.Errorf("%s holds the control token %q (%v)", r, c.ControlToken, err)
		}
		if _, err := Load(env(r, map[string]string{"LIGHTNING_CONTROL_TOKEN": ""})); err != nil {
			t.Errorf("%s asked for the control token: %v", r, err)
		}
	}
	if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_CONTROL_TOKEN": ""})); err == nil || !strings.Contains(err.Error(), "LIGHTNING_CONTROL_TOKEN is not set") {
		t.Errorf("control started without a control token: %v", err)
	}
	if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_CONTROL_TOKEN": "short"})); err == nil {
		t.Error("a short control token was accepted")
	}
}

// A demo that Launchpad gave no key is in the legacy mode and needs nothing else. One that was given
// a key needs its audience, and only control reads either.
func TestSignedLinksAreOptInAndControlsOnly(t *testing.T) {
	c, err := Load(env(RoleControl, nil))
	if err != nil || c.AccessPublicKey != "" || c.LaunchpadAud != "" {
		t.Fatalf("legacy mode: %+v, %v", c, err)
	}
	c, err = Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": "MFkw", "LIGHTNING_LAUNCHPAD_AUD": "lightning-inventory/3f9a1c"}))
	if err != nil || c.AccessPublicKey != "MFkw" || c.LaunchpadAud != "lightning-inventory/3f9a1c" {
		t.Fatalf("signed mode: %+v, %v", c, err)
	}
	if c, err = Load(env(RoleControl, map[string]string{"LIGHTNING_LAUNCHPAD_AUD": "lightning-inventory/default"})); err != nil || c.AccessPublicKey != "" {
		t.Errorf("an audience with no key: %+v, %v", c, err)
	}
	// A key with no audience, or one that is not <demo>/<instance>, stops the task.
	for _, aud := range []string{"", "lightning-inventory", "/3f9a1c", "a/b/c", "a b/c", "lightning-inventory/"} {
		_, err := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": "MFkw", "LIGHTNING_LAUNCHPAD_AUD": aud}))
		if err == nil || !strings.Contains(err.Error(), "LIGHTNING_LAUNCHPAD_AUD") {
			t.Errorf("the audience %q was accepted: %v", aud, err)
		}
	}
	if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": strings.Repeat("A", 513), "LIGHTNING_LAUNCHPAD_AUD": "a/b"})); err == nil {
		t.Error("a key too long to be a P-256 key was accepted")
	}
	// The workers never read them.
	for _, r := range []string{RoleProducer, RoleQuery} {
		c, err := Load(env(r, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": "MFkw", "LIGHTNING_LAUNCHPAD_AUD": "x"}))
		if err != nil || c.AccessPublicKey != "" || c.LaunchpadAud != "" {
			t.Errorf("%s read the access link settings: %+v, %v", r, c, err)
		}
	}
	// The log line says which mode, and holds neither the key nor a token.
	signed, _ := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": "MFkwSECRETKEYTEXT", "LIGHTNING_LAUNCHPAD_AUD": "lightning-inventory/3f9a1c"}))
	if s := fmt.Sprintf("%+v %v", signed, signed); !strings.Contains(s, "signed_links=true") || strings.Contains(s, "SECRETKEYTEXT") || strings.Contains(s, "control-token") {
		t.Errorf("the log line: %s", s)
	}
}

// Only the exact empty string is the legacy mode. A value that is white space is a key that cannot
// be used, not "no key": it must not open the demo to the raw token. Load keeps what it was given
// (so the check "is it empty" is made before anything is trimmed), and says that it is signed mode,
// which needs its audience.
func TestOnlyTheEmptyStringIsTheLegacyMode(t *testing.T) {
	for _, v := range []string{" ", "\t", "\n", "  \n ", "\u00a0"} {
		c, err := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": v, "LIGHTNING_LAUNCHPAD_AUD": "lightning-inventory/default"}))
		if err != nil || c.AccessPublicKey != v {
			t.Errorf("%q: kept as %q (%v): a white-space key is not no key", v, c.AccessPublicKey, err)
		}
		// And it is the signed mode's rules that apply to it.
		if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": v})); err == nil || !strings.Contains(err.Error(), "LIGHTNING_LAUNCHPAD_AUD") {
			t.Errorf("%q with no audience was taken for the legacy mode: %v", v, err)
		}
	}
	if c, err := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_PUBLIC_KEY": ""})); err != nil || c.AccessPublicKey != "" {
		t.Errorf("the empty string: %q, %v", c.AccessPublicKey, err)
	}
}

// The three tokens are three passwords. One shared by two of them would let the holder of one do what
// the other does: the access token opens the UI, the worker token the heartbeat, the control token
// the hook. The control task, which holds all three, will not start with two alike.
func TestTheThreeTokensMustDiffer(t *testing.T) {
	a, w, c := "access-token-access-token-1234", "worker-token-worker-token-1234", "control-token-control-token-1234"
	if _, err := Load(env(RoleControl, map[string]string{"LIGHTNING_ACCESS_TOKEN": a, "LIGHTNING_WORKER_TOKEN": w, "LIGHTNING_CONTROL_TOKEN": c})); err != nil {
		t.Fatalf("three tokens: %v", err)
	}
	for name, extra := range map[string]map[string]string{
		"access and worker":  {"LIGHTNING_ACCESS_TOKEN": a, "LIGHTNING_WORKER_TOKEN": a, "LIGHTNING_CONTROL_TOKEN": c},
		"access and control": {"LIGHTNING_ACCESS_TOKEN": a, "LIGHTNING_WORKER_TOKEN": w, "LIGHTNING_CONTROL_TOKEN": a},
		"worker and control": {"LIGHTNING_ACCESS_TOKEN": a, "LIGHTNING_WORKER_TOKEN": c, "LIGHTNING_CONTROL_TOKEN": c},
		"all three":          {"LIGHTNING_ACCESS_TOKEN": a, "LIGHTNING_WORKER_TOKEN": a, "LIGHTNING_CONTROL_TOKEN": a},
	} {
		_, err := Load(env(RoleControl, extra))
		if err == nil || !strings.Contains(err.Error(), "must all differ") {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && (strings.Contains(err.Error(), a) || strings.Contains(err.Error(), c)) {
			t.Errorf("%s: the error holds a token: %v", name, err)
		}
	}
	// A worker holds one token, so there is nothing to compare, and it is not asked for the others.
	for _, r := range []string{RoleProducer, RoleQuery} {
		if _, err := Load(env(r, map[string]string{"LIGHTNING_ACCESS_TOKEN": w, "LIGHTNING_CONTROL_TOKEN": w})); err != nil {
			t.Errorf("%s: %v", r, err)
		}
	}
}
