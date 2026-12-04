// Command server is the Lightning inventory demo: one binary that runs as the control
// service (UI, API, the read-only view of the Lightning Table, and the console that reads and
// writes one position at a time), as a producer task or as a query task, by
// LIGHTNING_ROLE. Terraform deploys the three as ECS services and tells each what it needs
// in environment variables (see docs/specs/launchpad.md).
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"lightninginv/frontend"
	"lightninginv/internal/catalog"
	"lightninginv/internal/catalogstore"
	"lightninginv/internal/config"
	"lightninginv/internal/confluentmetrics"
	"lightninginv/internal/cw"
	"lightninginv/internal/lightning"
	"lightninginv/internal/server"
	"lightninginv/internal/worker"
)

// ECS sends SIGTERM and kills the task after 30 seconds by default.
const shutdownGrace = 10 * time.Second

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, log, os.Getenv); err != nil {
		log.Error("The task exited with an error", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, log *slog.Logger, getenv func(string) string) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	log.Info("Starting", "config", cfg)
	switch cfg.Role {
	case config.RoleControl:
		return runControl(ctx, cfg)
	case config.RoleProducer:
		return runProducer(ctx, cfg)
	default:
		return runQuery(ctx, cfg)
	}
}

// seedFor gives every task a different random stream, so two tasks do not send the same
// events or ask the same questions.
func seedFor(c *worker.Control) uint64 {
	var s uint64
	for _, b := range []byte(c.ID) {
		s = s*131 + uint64(b)
	}
	return s ^ uint64(time.Now().UnixNano())
}

func runControl(ctx context.Context, cfg config.Config) error {
	if !lightning.ValidTopic(cfg.Topic) {
		return fmt.Errorf("the topic %q is not a valid Lightning Table topic name", cfg.Topic)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.AWSRegion))
	if err != nil {
		return fmt.Errorf("could not load the AWS configuration: %w", err)
	}
	hc := &http.Client{Timeout: 30 * time.Second}
	// The catalogue's density is control's own, whatever becomes of the console: the size, the
	// number of positions and the console's check all follow it, and a bad console setting must
	// not take them away.
	cat, err := controlCatalogue(cfg)
	if err != nil {
		return err
	}
	// A key that is set and does not parse stops the task: it never falls back to the legacy mode,
	// which would open the demo to the raw token.
	links, err := newLinks(cfg)
	if err != nil {
		return err
	}
	con := newConsole(cfg, hc)
	defer con.close()
	store := newCatalogueStore(cfg, awsCfg)
	svc := server.New(server.Options{
		DemoName: cfg.DemoName, Region: cfg.AWSRegion, Topic: cfg.Topic, Namespace: cfg.MetricsNamespace,
		AccessToken: cfg.AccessToken, WorkerToken: cfg.WorkerToken,
		Links: links, ControlToken: cfg.ControlToken,
		EnvironmentID: cfg.EnvironmentID, KafkaClusterID: cfg.KafkaClusterID,
		Tables:    newTables(cfg, hc),
		Latency:   &cw.Reader{API: cloudwatch.NewFromConfig(awsCfg), Namespace: cfg.MetricsNamespace},
		Usage:     confluentmetrics.New(cfg.CloudAPIKey, cfg.CloudAPISecret, cfg.KafkaClusterID, cfg.Topic, hc),
		Catalog:   cat,
		Positions: con.positions,
		Writer:    con.writer,
		Store:     store,
		// Which loads run is the same table's second item (internal/catalogstore).
		Sim: store,
	})
	// The catalogue's size and the load's progress are the ones the last control task kept: they
	// are read before anything is served, because a plan with another size would have the
	// workers write keys that do not match the table.
	if err := restoreCatalogue(ctx, svc, restoreAttempts, restoreWait); err != nil {
		return err
	}
	assets, err := fs.Sub(frontend.Dist, "dist")
	if err != nil {
		return err
	}
	bg, cancelBG := context.WithCancel(ctx)
	defer cancelBG()
	go svc.Run(bg)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           svc.Handler(assets),
		ReadHeaderTimeout: 10 * time.Second,
		// CloudFront (origin_read_timeout) and the load balancer (idle_timeout) both wait 60 s
		// (tf/cloudfront.tf, tf/network.tf), so this is the limit. The slowest answers are a chart
		// read and a console request, each bounded at 10 s.
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// SIGTERM: stop taking requests and let the ones in flight finish. ECS kills the task
	// after its stop timeout (30 s by default), so the grace is shorter. Nothing is left to
	// undo: Terraform owns everything the demo made.
	cancelBG()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// newTables is the control task's reader of the table's status. It signs with the status
// account's key (CloudClusterAdmin, an administrator role: the app only GETs) and with no other.
// It is a function of its own so that a test can pin which key it uses.
func newTables(cfg config.Config, hc *http.Client) *lightning.Tables {
	return lightning.NewTables(cfg.EnvironmentID, cfg.KafkaClusterID, cfg.Topic, lightning.Auth{Key: cfg.StatusAPIKey, Secret: cfg.StatusAPISecret}, hc)
}

// newCatalogueStore is where control keeps the catalogue's state: the one DynamoDB table
// Terraform made for it, through the task role, which may read and write one item of it and
// nothing else.
func newCatalogueStore(cfg config.Config, awsCfg aws.Config) *catalogstore.Dynamo {
	return &catalogstore.Dynamo{API: dynamodb.NewFromConfig(awsCfg), Table: cfg.CatalogueTable}
}

// newLinks is the access gate's signed-link mode, or nil (the legacy mode) when Launchpad gave the
// demo no public key. A key that is set and cannot be used is an error.
func newLinks(cfg config.Config) (*server.LinkVerifier, error) {
	if cfg.AccessPublicKey == "" {
		return nil, nil
	}
	v, err := server.NewLinkVerifier(cfg.AccessPublicKey, cfg.LaunchpadAud)
	if err != nil {
		return nil, fmt.Errorf("LIGHTNING_ACCESS_PUBLIC_KEY is set and cannot be used, so the demo does not start: %w", err)
	}
	return v, nil
}

// restorer is what restoreCatalogue needs of the service.
type restorer interface {
	Restore(ctx context.Context) error
}

// How often, and how long apart, the control task tries to read the saved catalogue state
// before it gives up. The table was made, and the task role given its permission, a moment
// before the task starts, and a new permission can take a few seconds to be in effect.
const (
	// Four attempts, each at worst a read and a first write of 5 s apiece, with 3 s between
	// them, are 49 s at worst. The control service's health check grace (tf/ecs.tf) covers that
	// and the time the load balancer needs to see the task healthy; main_test.go checks it.
	restoreAttempts = 4
	restoreWait     = 3 * time.Second
)

// restoreCatalogue asks the service to take the saved catalogue state as its own, up to attempts
// times, wait apart. It fails if it cannot: a control that guessed the size or the load would
// tell the workers something the table does not hold. A saved record that is not usable fails at
// once: reading it again will not mend it, and trying again only delays the answer.
func restoreCatalogue(ctx context.Context, r restorer, attempts int, wait time.Duration) error {
	var err error
	for i := 1; i <= attempts; i++ {
		if err = r.Restore(ctx); err == nil {
			return nil
		}
		if ctx.Err() != nil || i == attempts || errors.Is(err, catalogstore.ErrNotUsable) {
			break
		}
		slog.Warn("Could not restore the catalogue's state; trying again", "attempt", i, "error", err, "retry_in", wait.String())
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	if errors.Is(err, catalogstore.ErrNotUsable) {
		// Nothing a restart does will mend it, so say what will.
		return fmt.Errorf("the catalogue's state could not be restored: %w (delete the item with id catalogue from the catalogue table to start afresh: see Restore in docs/specs/launchpad.md)", err)
	}
	return fmt.Errorf("the catalogue's state could not be restored: %w", err)
}

// newKafkaSender makes the console's Kafka client. A test replaces it to see which key the
// console connects with.
var newKafkaSender = worker.NewKafkaSender

// controlCatalogue is the full-size catalogue at the configured density: what control counts
// positions of and checks the console's against, at the size the operator chooses.
func controlCatalogue(cfg config.Config) (catalog.Catalog, error) {
	return catalog.New(cfg.LocationsPerSKU)
}

// console is what the inventory console needs. The zero value is a console that is off: the
// server answers 503 for its endpoints and everything else works.
type console struct {
	positions server.PositionReader
	writer    server.PositionWriter
	close     func()
}

// newConsole builds the console's codec and clients, for the control task. The
// console (Select, Query, Sell, Stock) works on one position at a time inside a request. It
// looks the position up with the console account's Global key and writes it with that account's
// Kafka key, never the producers' or the query tasks' keys. The Kafka client connects on the
// first write and creates no topic.
//
// If anything cannot be built it logs an Error and returns the console off. A bad console
// setting must not take down the UI, the heartbeat and every load with it: the demo's other
// parts do not depend on the console. (config.Load has already refused missing values; this is
// for one that is there and wrong.)
func newConsole(cfg config.Config, hc *http.Client) console {
	off := console{close: func() {}}
	codec, err := worker.NewCodec(cfg.ValueSchemaID)
	if err != nil {
		slog.Error("The inventory console is off: its schema id is invalid", "error", err)
		return off
	}
	sender, err := newKafkaSender(cfg.KafkaBootstrap, cfg.ConsoleKafkaAPIKey, cfg.ConsoleKafkaAPISecret, cfg.Topic)
	if err != nil {
		slog.Error("The inventory console is off: its Kafka client could not be made", "error", err)
		return off
	}
	return console{
		positions: lightning.NewQuerier(cfg.AWSRegion, cfg.EnvironmentID, cfg.KafkaClusterID, lightning.Auth{Key: cfg.ConsoleGlobalAPIKey, Secret: cfg.ConsoleGlobalAPISecret}, hc),
		writer:    &worker.Writer{Codec: codec, Sender: sender},
		close:     sender.Close,
	}
}

func runProducer(ctx context.Context, cfg config.Config) error {
	cat, err := catalog.New(cfg.LocationsPerSKU)
	if err != nil {
		return err
	}
	codec, err := worker.NewCodec(cfg.ValueSchemaID)
	if err != nil {
		return err
	}
	sender, err := worker.NewKafkaSender(cfg.KafkaBootstrap, cfg.KafkaAPIKey, cfg.KafkaAPISecret, cfg.Topic)
	if err != nil {
		return err
	}
	defer sender.Close()
	ctl := worker.NewControl(cfg.ControlURL, cfg.WorkerToken)
	p := &worker.Producer{Ctl: ctl, Sender: sender, Codec: codec, Catalog: cat, Seed: seedFor(ctl)}
	p.Run(ctx)
	return nil
}

func runQuery(ctx context.Context, cfg config.Config) error {
	cat, err := catalog.New(cfg.LocationsPerSKU)
	if err != nil {
		return err
	}
	if !lightning.ValidTopic(cfg.Topic) {
		return fmt.Errorf("the topic %q is not a valid Lightning Table topic name", cfg.Topic)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.AWSRegion))
	if err != nil {
		return fmt.Errorf("could not load the AWS configuration: %w", err)
	}
	// Many requests in flight to one host: keep enough connections (HTTP/2 shares them).
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        worker.MaxInFlight,
		MaxIdleConnsPerHost: worker.MaxInFlight,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	qc := lightning.NewQuerier(cfg.AWSRegion, cfg.EnvironmentID, cfg.KafkaClusterID,
		lightning.Auth{Key: cfg.GlobalAPIKey, Secret: cfg.GlobalAPISecret}, &http.Client{Transport: tr})
	ctl := worker.NewControl(cfg.ControlURL, cfg.WorkerToken)
	q := &worker.Querier{
		Ctl: ctl, Query: qc.Query, Rec: cw.NewRecorder(),
		Pub:   &cw.Publisher{API: cloudwatch.NewFromConfig(awsCfg), Namespace: cfg.MetricsNamespace},
		Topic: cfg.Topic, Catalog: cat, MissRatio: cfg.MissRatio, Seed: seedFor(ctl),
	}
	q.Run(ctx)
	return nil
}
