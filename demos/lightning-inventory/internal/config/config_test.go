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
		"LIGHTNING_TOPIC": "inventory_positions", "LIGHTNING_WORKER_TOKEN": tok,
		"LIGHTNING_ENVIRONMENT_ID": "env-1", "LIGHTNING_KAFKA_CLUSTER_ID": "lkc-1",
		"LIGHTNING_METRICS_NAMESPACE": "LightningInventory/d-1", "LIGHTNING_CATALOGUE_TABLE": "d-1-catalogue",
		"LIGHTNING_GLOBAL_API_KEY": "k", "LIGHTNING_GLOBAL_API_SECRET": "s",
		"LIGHTNING_ACCESS_TOKEN": tok, "LIGHTNING_STATUS_API_KEY": "st", "LIGHTNING_STATUS_API_SECRET": "sts", "LIGHTNING_CLOUD_API_KEY": "m", "LIGHTNING_CLOUD_API_SECRET": "ms",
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
