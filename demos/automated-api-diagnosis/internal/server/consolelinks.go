package server

// The Resources page: what the demo made in Confluent Cloud, each with a link into the
// Confluent Cloud console. Every link is built here, from identifiers the server was given,
// and the browser supplies none of it.
//
// Confluent documents none of these paths. The ones below are the ones believed to work and
// none has been opened against a live console yet, so every link says verified: false, and the
// page says so beside it. A kind whose own page is not known links to the nearest page that is,
// and its description says that. docs/specs/launchpad.md keeps a table of every pattern, and
// contract_test.go fails if that table and the patterns here part. Flip Verified, and record the
// date there, only after opening the link.

import (
	"net/url"
	"regexp"
)

const consoleBase = "https://confluent.cloud"

// ConsolePattern is one path of the Confluent Cloud console this file builds a link from.
// Verified is whether someone has opened it against a live console and it worked. It is false
// for every pattern until then, and the docs table says the same.
type ConsolePattern struct {
	Name     string
	Pattern  string
	Verified bool
}

// The patterns, with <env>, <lkc> and <topic> filled in by the builders below.
var (
	patEnvironment = ConsolePattern{Name: "environment", Pattern: consoleBase + "/environments/<env>/clusters"}
	patCluster     = ConsolePattern{Name: "cluster", Pattern: consoleBase + "/environments/<env>/clusters/<lkc>"}
	patTopic       = ConsolePattern{Name: "topic", Pattern: consoleBase + "/environments/<env>/clusters/<lkc>/topics/<topic>/overview"}
	patFlink       = ConsolePattern{Name: "flink", Pattern: consoleBase + "/environments/<env>/flink"}
)

// ConsolePatterns lists every pattern, for the contract test that keeps the docs in step.
func ConsolePatterns() []ConsolePattern {
	return []ConsolePattern{patEnvironment, patCluster, patTopic, patFlink}
}

// The keys of Config.ResourceNames: the Terraform resources whose names the page shows.
// tf/ecs.tf (local.resource_names) sets them from the resources themselves.
const (
	KeyAlterWatermark       = "alter_watermark"
	KeyCreateUnhealthy      = "create_unhealthy_events"
	KeyDetectAnomalies      = "detect_anomalies"
	KeyCreateAnomalies      = "create_anomalies"
	KeyCreateAnomalyReports = "create_anomaly_reports"
	KeyEmitAfterGap         = "emit_after_gap"
	KeyAIModel              = "ai_model"
	KeyAIAgent              = "ai_agent"
	KeyAIReports            = "ai_reports"
	KeyBedrockConnection    = "bedrock_connection"
	KeyEmitAfterGapArtifact = "emit_after_gap_artifact"
)

// ResourceKeys are the keys the server reads, for the contract test.
func ResourceKeys() []string {
	return []string{
		KeyAlterWatermark, KeyCreateUnhealthy, KeyDetectAnomalies, KeyCreateAnomalies, KeyCreateAnomalyReports,
		KeyEmitAfterGap, KeyAIModel, KeyAIAgent, KeyAIReports, KeyBedrockConnection, KeyEmitAfterGapArtifact,
	}
}

// The topics Flink makes from its statements. They have no Terraform resource, so the names
// are constants checked against the SQL by contract_test.go, like the other two in deps.go.
const AnomaliesTopic = "api_anomalies"

// Resource is one line of the Resources page.
type Resource struct {
	// Group is the heading it is listed under.
	Group string `json:"group"`
	Name  string `json:"name"`
	// Kind is what it is: environment, cluster, topic, schema-subject, flink-compute-pool,
	// flink-statement, flink-connection or flink-artifact.
	Kind string `json:"kind"`
	URL  string `json:"url"`
	// Description says what it is for, and where the link lands when that is not the thing itself.
	Description string `json:"description"`
	// Verified is whether the link has been opened against a live console and worked. The page
	// warns beside a link that is not.
	Verified bool `json:"verified"`
}

// consoleID is what an identifier in a link must look like: the ids Confluent Cloud hands out
// (env-…, lkc-…) and the topic names this demo uses. It is the whole defence of the path, since
// url.PathEscape leaves ".." as it is.
var consoleID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// consoleLinks builds the links. A builder returns "" when an id it needs is not an id, and the
// page then leaves that link, and the entry it belongs to, out.
type consoleLinks struct {
	env, cluster     string
	envOK, clusterOK bool
}

func newConsoleLinks(env, cluster string) consoleLinks {
	return consoleLinks{env: env, cluster: cluster, envOK: consoleID.MatchString(env), clusterOK: consoleID.MatchString(cluster)}
}

func seg(s string) string { return url.PathEscape(s) }

func (c consoleLinks) environment() string {
	if !c.envOK {
		return ""
	}
	return consoleBase + "/environments/" + seg(c.env) + "/clusters"
}

func (c consoleLinks) clusterPage() string {
	if !c.envOK || !c.clusterOK {
		return ""
	}
	return consoleBase + "/environments/" + seg(c.env) + "/clusters/" + seg(c.cluster)
}

func (c consoleLinks) topic(name string) string {
	if !consoleID.MatchString(name) {
		return ""
	}
	page := c.clusterPage()
	if page == "" {
		return ""
	}
	return page + "/topics/" + seg(name) + "/overview"
}

func (c consoleLinks) flink() string {
	if !c.envOK {
		return ""
	}
	return consoleBase + "/environments/" + seg(c.env) + "/flink"
}

// warnLinkOnce logs that a link was left out, once for each reason for the life of the process: the
// page is read on every visit. It does not repeat the id, which came from the environment.
func (s *Service) warnLinkOnce(what string) {
	if _, seen := s.linkWarned.LoadOrStore(what, true); !seen {
		s.log.Warn("Left links out of the Resources page: an identifier is not a valid Confluent Cloud id", "identifier", what)
	}
}

// Resources lists the demo's Confluent Cloud objects, grouped, with a console link for each.
// What the server was not told is left out, and the AI agent's objects appear only when the
// agent was deployed.
func (s *Service) Resources() []Resource {
	cfg := s.cfg
	l := newConsoleLinks(cfg.EnvironmentID, cfg.KafkaClusterID)
	if !l.envOK {
		s.warnLinkOnce("environment id")
	}
	if !l.clusterOK {
		s.warnLinkOnce("cluster id")
	}
	if !consoleID.MatchString(cfg.Topic) {
		s.warnLinkOnce("topic name")
	}
	var out []Resource
	// A link is as verified as the pattern it was built from.
	add := func(group, name, kind string, pat ConsolePattern, link, desc string) {
		if name == "" || link == "" {
			return
		}
		out = append(out, Resource{Group: group, Name: name, Kind: kind, URL: link, Description: desc, Verified: pat.Verified})
	}
	named := func(key string) string { return cfg.ResourceNames[key] }

	const (
		gCloud  = "Confluent Cloud"
		gTopics = "Topics"
		gFlink  = "Flink"
		gAI     = "AI agent"
	)
	add(gCloud, cfg.DemoName, "environment", patEnvironment, l.environment(),
		"The environment, "+cfg.EnvironmentID+". It holds the cluster, Schema Registry and Flink. The link lists the environment's clusters.")
	add(gCloud, cfg.DemoName, "cluster", patCluster, l.clusterPage(),
		"The Kafka cluster, "+cfg.KafkaClusterID+", on "+cfg.AWSRegion+".")

	add(gTopics, cfg.Topic, "topic", patTopic, l.topic(cfg.Topic),
		"Where the simulator writes the gateway logs, as Avro.")
	add(gTopics, cfg.Topic+"-value", "schema-subject", patTopic, l.topic(cfg.Topic),
		"The Avro schema of the gateway logs. The link opens the topic: its Schema tab holds the subject. A direct link to the schema is not known.")
	add(gTopics, UnhealthyEventsTopic, "topic", patTopic, l.topic(UnhealthyEventsTopic),
		"Flink's verdict for every API and 10-second window. The Service health view reads it.")
	add(gTopics, AnomaliesTopic, "topic", patTopic, l.topic(AnomaliesTopic),
		"Only the windows Flink flagged as anomalous. The AI agent reads it.")
	if cfg.AIReports {
		add(gTopics, AnomalyReportsTopic, "topic", patTopic, l.topic(AnomalyReportsTopic),
			"The AI agent's write-ups. The AI reports tab reads it.")
	}

	if cfg.FlinkComputePoolID != "" {
		add(gFlink, cfg.FlinkComputePoolID, "flink-compute-pool", patFlink, l.flink(),
			"The compute pool every statement runs in. The link opens the environment's Flink page: a direct link to the pool is not known.")
	}
	const stmtNote = " The link opens the environment's Flink page. Pick the compute pool, then Statements: a direct link to a statement is not known."
	add(gFlink, named(KeyAlterWatermark), "flink-statement", patFlink, l.flink(),
		"Makes the logs' own timestamp the event time."+stmtNote)
	add(gFlink, named(KeyCreateUnhealthy), "flink-statement", patFlink, l.flink(),
		"Creates the table behind "+UnhealthyEventsTopic+"."+stmtNote)
	add(gFlink, named(KeyDetectAnomalies), "flink-statement", patFlink, l.flink(),
		"Runs for as long as the demo does. It scores each API's error rate per 10-second window, after a five-minute baseline."+stmtNote)
	add(gFlink, named(KeyCreateAnomalies), "flink-statement", patFlink, l.flink(),
		"Copies the anomalous windows into "+AnomaliesTopic+"."+stmtNote)
	add(gFlink, named(KeyCreateAnomalyReports), "flink-statement", patFlink, l.flink(),
		"Creates the table behind "+AnomalyReportsTopic+"."+stmtNote)

	if cfg.AIReports {
		const aiNote = " The link opens the environment's Flink page: a direct link is not known."
		add(gAI, named(KeyBedrockConnection), "flink-connection", patFlink, l.flink(),
			"The Flink connection to Amazon Bedrock, which the model uses."+aiNote)
		add(gAI, named(KeyEmitAfterGapArtifact), "flink-artifact", patFlink, l.flink(),
			"The uploaded jar of EmitAfterGap, a function that passes on one row per API and status every five minutes."+aiNote)
		add(gAI, named(KeyEmitAfterGap), "flink-statement", patFlink, l.flink(),
			"Registers EmitAfterGap as a Flink function."+stmtNote)
		add(gAI, named(KeyAIModel), "flink-statement", patFlink, l.flink(),
			"Creates the model that calls Bedrock."+stmtNote)
		add(gAI, named(KeyAIAgent), "flink-statement", patFlink, l.flink(),
			"Creates the agent that investigates each anomaly."+stmtNote)
		add(gAI, named(KeyAIReports), "flink-statement", patFlink, l.flink(),
			"Runs for as long as the demo does. It sends each anomaly to the agent and writes the answer to "+AnomalyReportsTopic+"."+stmtNote)
	}
	return out
}
