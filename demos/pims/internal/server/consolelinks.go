package server

import (
	"log/slog"
	"net/url"
	"regexp"

	"pims/internal/terraform"
)

// Resource is something the demo made in Confluent Cloud, and where to look at it.
type Resource struct {
	// Group is the heading it is listed under.
	Group string `json:"group"`
	Name  string `json:"name"`
	// Kind is what it is: environment, kafka-cluster, topic, tableflow or schema-registry.
	Kind string `json:"kind"`
	// URL is a link into the Confluent Cloud console.
	URL string `json:"url"`
	// Description says what the link opens. Where there is no link to the thing itself it says
	// so, and which page the link opens instead.
	Description string `json:"description"`
	// Verified is true only once someone has opened this pattern in a live console and seen it
	// land where it says. Confluent does not document its console paths, so every pattern here
	// starts false, and the page shows a note beside each link that is.
	Verified bool `json:"verified"`
}

// consoleBase is the Confluent Cloud console.
const consoleBase = "https://confluent.cloud"

// Every console address is built here, from the ids the server knows, and nowhere else. The
// patterns are not documented by Confluent. They are listed, with whether each has been
// opened against a live console, in docs/specs/launchpad.md ("Console links"): change them
// together. A thing whose own page is not known links to the nearest page that is, and its
// description says so.
//
// Each pattern has a flag. Set it to true only after opening the pattern against a live
// console and seeing it land where it says, and record the date in docs/specs/launchpad.md.
const (
	environmentVerified = false
	clusterVerified     = false
	topicVerified       = false
)

// environmentURL is the environment's page, which lists its clusters.
func environmentURL(env string) string {
	return consoleBase + "/environments/" + url.PathEscape(env) + "/clusters"
}

// clusterURL is a Kafka cluster's page.
func clusterURL(env, cluster string) string {
	return environmentURL(env) + "/" + url.PathEscape(cluster)
}

// topicURL is a topic's overview page.
func topicURL(env, cluster, topic string) string {
	return clusterURL(env, cluster) + "/topics/" + url.PathEscape(topic) + "/overview"
}

// plainID is what an id that goes into a console address must look like: Confluent's own are
// like env-abc12 and lkc-xyz34, and a topic name here is a table name. PathEscape leaves ".."
// alone, so the value is checked and not just escaped.
var plainID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// consoleLinks lists the demo's Confluent Cloud objects with a link into the console for
// each. A link is left out, with a warning, when an id it is built from is not a plain id; the
// warning says which kind of id, not its value. A group is left out when the ids it needs are
// not known. log may be nil.
func consoleLinks(o terraform.Outputs, log *slog.Logger) []Resource {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	bad := func(kind string) {
		log.Warn("A console link was left out because an id is not a plain name", "id", kind)
	}
	out := []Resource{} // an empty list, not null, in the JSON
	// An empty id is not a plain one either.
	if !plainID.MatchString(o.EnvironmentID) {
		bad("environment")
		return out
	}
	const cc = "Confluent Cloud"
	out = append(out, Resource{
		Group: cc, Name: "Environment " + o.EnvironmentID, Kind: "environment",
		URL: environmentURL(o.EnvironmentID), Description: "The environment that holds the cluster and Schema Registry.",
		Verified: environmentVerified,
	})
	if o.SchemaRegistryClusterID != "" {
		out = append(out, Resource{
			Group: cc, Name: "Schema Registry " + o.SchemaRegistryClusterID, Kind: "schema-registry",
			URL:         environmentURL(o.EnvironmentID),
			Description: "No direct link: opens the environment page.",
			Verified:    environmentVerified,
		})
	}
	if !plainID.MatchString(o.KafkaClusterID) {
		bad("cluster")
		return out
	}
	out = append(out, Resource{
		Group: cc, Name: "Kafka cluster " + o.KafkaClusterID, Kind: "kafka-cluster",
		URL: clusterURL(o.EnvironmentID, o.KafkaClusterID), Description: "The cluster the Debezium connector writes to.",
		Verified: clusterVerified,
	})
	var topics []string
	for _, t := range o.Topics {
		if !plainID.MatchString(t) {
			bad("topic")
			continue
		}
		topics = append(topics, t)
	}
	for _, t := range topics {
		out = append(out, Resource{
			Group: "Topics", Name: t, Kind: "topic",
			URL: topicURL(o.EnvironmentID, o.KafkaClusterID, t), Description: "The change events of the " + t + " table.",
			Verified: topicVerified,
		})
	}
	for _, t := range topics {
		out = append(out, Resource{
			Group: "Tableflow", Name: t, Kind: "tableflow",
			URL:         topicURL(o.EnvironmentID, o.KafkaClusterID, t),
			Description: "No direct link: opens the topic page.",
			Verified:    topicVerified,
		})
	}
	return out
}
