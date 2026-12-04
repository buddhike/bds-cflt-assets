package server

import (
	"net/url"
	"regexp"
)

// The Resources page: the things this demo made in Confluent Cloud, each with a link into the
// console. This is the only file that builds one.
//
// Confluent does not document the paths of the console's pages. Every pattern below is one the
// owner is confident of, and none has been opened against a live console from here, so every
// link is sent with verified false and the page says so. A pattern is verified by opening it once
// against a live console: then flip its constant to true, and record the date beside it in
// docs/specs/launchpad.md ("Console links"). A kind that has no pattern of its own links to the
// nearest page that does, and its description says so: no path is made up.

const consoleBase = "https://confluent.cloud"

// Whether each pattern has been opened against a live console. All are false until someone has.
const (
	verifiedEnvironmentLink = false // /environments/<env>/clusters
	verifiedClusterLink     = false // /environments/<env>/clusters/<lkc>
	verifiedTopicLink       = false // /environments/<env>/clusters/<lkc>/topics/<topic>/overview
)

// Resource is one thing the demo made, and where to see it in the Confluent Cloud console.
type Resource struct {
	// Group is the heading it is listed under.
	Group string `json:"group"`
	// Name is what the object is called.
	Name string `json:"name"`
	// Kind is what it is: environment, kafka_cluster, topic, schema_subject or lightning_table.
	Kind string `json:"kind"`
	// URL is a page of the console: the object's own, or the nearest page that exists (Description
	// says which).
	URL         string `json:"url"`
	Description string `json:"description"`
	// Verified is true only for a link whose pattern was opened against a live console.
	Verified bool `json:"verified"`
}

// consoleID is what an environment id, a cluster id or a topic name looks like. Anything else
// (an empty id, a "..", a slash) is not made into a link: the page is empty rather than wrong.
var consoleID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func consoleURL(segments ...string) string {
	u := consoleBase
	for _, s := range segments {
		u += "/" + url.PathEscape(s)
	}
	return u
}

// Resources lists the demo's Confluent Cloud objects. It is empty when the service does not know
// the environment and cluster (a test), or is given an id that is not one.
func (s *Service) Resources() []Resource {
	env, lkc, topic := s.o.EnvironmentID, s.o.KafkaClusterID, s.o.Topic
	if !consoleID.MatchString(env) || !consoleID.MatchString(lkc) || !consoleID.MatchString(topic) {
		return []Resource{}
	}
	clusterURL := consoleURL("environments", env, "clusters", lkc)
	topicURL := consoleURL("environments", env, "clusters", lkc, "topics", topic, "overview")
	return []Resource{
		{
			Group: "Confluent Cloud", Name: s.o.DemoName, Kind: "environment",
			URL:         consoleURL("environments", env, "clusters"),
			Description: "The environment " + env + ", with the cluster and everything else this demo made. Opens its clusters.",
			Verified:    verifiedEnvironmentLink,
		},
		{
			Group: "Confluent Cloud", Name: lkc, Kind: "kafka_cluster",
			URL:         clusterURL,
			Description: "The Standard cluster the topic is in.",
			Verified:    verifiedClusterLink,
		},
		{
			Group: "Data", Name: topic, Kind: "topic",
			URL:         topicURL,
			Description: "The topic of inventory positions, keyed by SKU and location, with 6 partitions.",
			Verified:    verifiedTopicLink,
		},
		{
			Group: "Data", Name: topic + "-value", Kind: "schema_subject",
			URL:         topicURL,
			Description: "The Avro schema of a position (sku, location_id, quantity). Opens the topic: Confluent does not document a link to a schema subject.",
			Verified:    false,
		},
		{
			Group: "Data", Name: topic, Kind: "lightning_table",
			URL:         topicURL,
			Description: "The Lightning Table is named like the topic and is what the queries ask. Opens the topic: Confluent does not document a link to a Lightning Table.",
			Verified:    false,
		},
	}
}
