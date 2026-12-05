package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tdotmich/talkdesk_exporter/internal/config"
	"github.com/tdotmich/talkdesk_exporter/internal/metrics"
	"github.com/tdotmich/talkdesk_exporter/internal/talkdesk"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/exporter-toolkit/web"
)

// version is set at build time by the release pipeline (-ldflags "-X main.version=...").
var version = "dev"

func main() {

	var configFilePath string
	var listenAddress string
	var webConfigFilePath string
	var showVersion bool

	flag.StringVar(
		&configFilePath,
		"config.file",
		"talkdesk_exporter.yaml",
		"Path to the exporter configuration file",
	)

	flag.StringVar(
		&listenAddress,
		"web.listen-address",
		":10060",
		"Address for the Prometheus metrics server",
	)

	flag.StringVar(
		&webConfigFilePath,
		"web.config.file",
		"",
		"Optional path to a web config file that turns on TLS or basic auth for /metrics",
	)

	flag.BoolVar(
		&showVersion,
		"version",
		false,
		"Print the version and exit",
	)

	flag.Parse()

	if showVersion {
		fmt.Println("talkdesk_exporter", version)
		return
	}

	// ctx is cancelled when we get Ctrl+C or SIGTERM (for example from systemd or Kubernetes).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	defer stop()

	cfg, err := config.Load(configFilePath)

	if err != nil {
		log.Fatal(err)
	}

	log.Printf("Starting talkdesk_exporter %s", version)
	log.Printf("Talkdesk API URL: %s", cfg.Talkdesk.BaseAPIURL)
	log.Printf("Talkdesk Token URL: %s", cfg.Talkdesk.TokenURL)
	log.Printf("Exporter listening address: %s", listenAddress)

	// Step 1: start the /metrics server first so Prometheus/OTel can scrape immediately
	// and alert on talkdesk_live_stream_connected == 0 even if Talkdesk is temporarily unreachable at startup.
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	metricConfigs := make([]metrics.QueryConfig, 0, len(cfg.Talkdesk.LiveQueries))
	querySpecs := make([]talkdesk.QuerySpec, 0, len(cfg.Talkdesk.LiveQueries))
	for _, q := range cfg.Talkdesk.LiveQueries {
		metricConfigs = append(metricConfigs, metrics.QueryConfig{
			Alias:      q.Alias,
			GroupLabel: q.GroupLabel,
			Type:       q.Type,
		})
		querySpecs = append(querySpecs, talkdesk.QuerySpec{
			Query:      q.Query,
			Alias:      q.Alias,
			Params:     q.Params,
			Filters:    q.Filters,
			GroupLabel: q.GroupLabel,
			Type:       q.Type,
		})
	}

	exporterMetrics := metrics.New(registry, metricConfigs)

	landingPage, err := web.NewLandingPage(web.LandingConfig{
		Name:        "Talkdesk Exporter",
		Description: "Prometheus exporter for Talkdesk Live",
		Version:     version,
		Links: []web.LandingLinks{
			{Address: "/metrics", Text: "Metrics"},
		},
	})
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.Handle("/", landingPage)

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// The exporter toolkit is the standard Prometheus web server. With -web.config.file
	// it adds TLS and basic auth. Without it, it serves plain HTTP.
	webFlags := &web.FlagConfig{
		WebListenAddresses: &[]string{listenAddress},
		WebSystemdSocket:   new(bool),
		WebConfigFile:      &webConfigFilePath,
	}

	go func() {
		err := web.ListenAndServe(server, webFlags, slog.Default())
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("metrics server: %v", err)
		}
	}()

	talkdeskClient := talkdesk.NewClient(
		cfg.Talkdesk.TokenURL,
		cfg.Talkdesk.ClientID,
		cfg.Talkdesk.ClientSecret,
		cfg.Talkdesk.BaseAPIURL,
	)

	// Step 2: discover queries on the account, retrying transient network/5xx errors
	// while failing fast on permanent auth/configuration errors (including OAuth2 4xx).
	liveQueries, err := talkdeskClient.ListQueriesWithRetry(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Fatal(err)
		}
		shutdownServer(server)
		return
	}

	log.Printf("Retrieved %d Talkdesk Live queries", liveQueries.Count)

	for _, liveQuery := range liveQueries.Embedded.Queries {
		log.Printf("Live query: name=%s, id=%s", liveQuery.Name, liveQuery.ID)
	}

	// Step 3: resolve the configured query names to IDs.
	resolvedQueries, err := talkdesk.ResolveLiveQueries(liveQueries, querySpecs)
	if err != nil {
		log.Fatal(err)
	}

	for _, liveQuery := range resolvedQueries {
		log.Printf(
			"Selected Live query: alias=%s name=%s id=%s group_label=%q type=%q",
			liveQuery.Alias,
			liveQuery.Name,
			liveQuery.ID,
			liveQuery.GroupLabel,
			liveQuery.Type,
		)
	}

	// Step 4: subscribe to the queries (chunked into <=16 per subscription) and update metrics.
	err = talkdeskClient.RunStreams(ctx, resolvedQueries, exporterMetrics)

	if err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}

	shutdownServer(server)
}

func shutdownServer(server *http.Server) {
	log.Printf("Shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("shut down metrics server: %v", err)
	}
}
