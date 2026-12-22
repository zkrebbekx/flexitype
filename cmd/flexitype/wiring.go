package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"github.com/jmoiron/sqlx"

	"github.com/zkrebbekx/flexitype"
	"github.com/zkrebbekx/flexitype/application/outbox"
	"github.com/zkrebbekx/flexitype/application/webhook"
	"github.com/zkrebbekx/flexitype/infrastructure/gcppubsub"
	"github.com/zkrebbekx/flexitype/internal/config"
	"github.com/zkrebbekx/flexitype/internal/shutdown"
	"github.com/zkrebbekx/flexitype/pkg/blob"
	"github.com/zkrebbekx/flexitype/pkg/events"
	"github.com/zkrebbekx/flexitype/pkg/health"
	"github.com/zkrebbekx/flexitype/pkg/logger"
	"github.com/zkrebbekx/flexitype/pkg/metrics"
	"github.com/zkrebbekx/flexitype/pkg/ratelimit"
	"github.com/zkrebbekx/flexitype/pkg/serviceaccount"
)

// serviceOptions builds the service options from the configuration. It also
// returns the Pub/Sub client when one is configured, so shutdown can close
// it.
func serviceOptions(ctx context.Context, cfg *config.Config, log *logger.Logger, envWebhookURL string) ([]flexitype.Option, *pubsub.Client, error) {
	// Client hooks for the standalone service come from the environment:
	// a signed webhook endpoint is the zero-code integration; embedded
	// deployments register richer hooks (pub/sub, funcs) in Go. With the
	// outbox on, the env webhook becomes a managed subscription instead
	// (retries, backoff, dead-lettering) — see the bootstrap below.
	var opts []flexitype.Option
	if envWebhookURL != "" && !cfg.EnableOutbox {
		opts = append(opts, flexitype.WithWebhook("env-webhook", events.WebhookConfig{
			URL:    envWebhookURL,
			Secret: os.Getenv("FLEXITYPE_WEBHOOK_SECRET"),
		}))
		log.Info().Str("url", envWebhookURL).Msg("event webhook registered")
	}
	// Google Cloud Pub/Sub: every event publishes to one topic with
	// filterable attributes. Prefer this over raw webhooks when consumers
	// already live on GCP — Pub/Sub brings its own consumer groups,
	// replay and dead-letter topics.
	var pubsubClient *pubsub.Client
	if cfg.PubSubProject != "" {
		var err error
		pubsubClient, err = pubsub.NewClient(ctx, cfg.PubSubProject)
		if err != nil {
			return nil, nil, fmt.Errorf("connect pub/sub: %w", err)
		}
		publisher := pubsubClient.Publisher(cfg.PubSubTopic)
		var pubsubOpts []gcppubsub.Option
		if cfg.PubSubOrdering {
			publisher.EnableMessageOrdering = true
			pubsubOpts = append(pubsubOpts, gcppubsub.WithOrderingKey(gcppubsub.PerAggregate))
		}
		opts = append(opts, flexitype.WithHandler(gcppubsub.New("gcp-pubsub", publisher, pubsubOpts...)))
		log.Info().Str("project", cfg.PubSubProject).Str("topic", cfg.PubSubTopic).
			Bool("ordering", cfg.PubSubOrdering).Msg("gcp pub/sub publisher registered")
	}

	opts = append(opts,
		flexitype.WithRollbackObserver(func(_ context.Context, err error) {
			log.Warn().Err(err).Msg("unit of work rolled back")
		}),
		flexitype.WithDispatchObserver(func(_ context.Context, err error) {
			// The write committed; a subscriber failed after commit. Surface it
			// without failing the request (at-least-once needs the outbox).
			log.Error().Err(err).Msg("post-commit event dispatch failed")
		}),
		flexitype.WithBackgroundErrorObserver(func(err error) {
			log.Error().Err(err).Msg("background scheduler error")
		}),
	)
	if !cfg.EnableSearch {
		opts = append(opts, flexitype.WithoutSearch())
		log.Info().Msg("search feature disabled")
	}
	if !cfg.EnableActivity {
		opts = append(opts, flexitype.WithoutActivityLog())
		log.Info().Msg("activity history disabled")
	}
	if cfg.EnableOutbox {
		opts = append(opts, outboxOptions(cfg, log)...)
	}
	more, err := featureOptions(cfg, log)
	if err != nil {
		return nil, nil, err
	}
	return append(opts, more...), pubsubClient, nil
}

// outboxOptions is the transactional outbox and the delivery loops it
// drives.
func outboxOptions(cfg *config.Config, log *logger.Logger) []flexitype.Option {
	var opts []flexitype.Option
	relayOpts := []outbox.RelayOption{outbox.WithErrorObserver(func(err error) {
		log.Error().Err(err).Msg("outbox relay error")
	})}
	if cfg.RelayInterval > 0 {
		relayOpts = append(relayOpts, outbox.WithInterval(cfg.RelayInterval))
	}
	if cfg.RelayBatchSize > 0 {
		relayOpts = append(relayOpts, outbox.WithBatchSize(cfg.RelayBatchSize))
	}
	if cfg.RelayLeaseTTL > 0 {
		relayOpts = append(relayOpts, outbox.WithLeaseTTL(cfg.RelayLeaseTTL))
	}
	opts = append(opts, flexitype.WithOutbox(relayOpts...))
	if cfg.OutboxMaxAttempts > 0 {
		opts = append(opts, flexitype.WithOutboxMaxAttempts(cfg.OutboxMaxAttempts))
	}
	if cfg.OutboxRetryCeiling > 0 {
		opts = append(opts, flexitype.WithOutboxRetryCeiling(cfg.OutboxRetryCeiling))
	}

	workerOpts := []webhook.WorkerOption{webhook.WithWorkerErrorObserver(func(err error) {
		log.Error().Err(err).Msg("webhook delivery worker error")
	})}
	if cfg.WorkerInterval > 0 {
		workerOpts = append(workerOpts, webhook.WithWorkerInterval(cfg.WorkerInterval))
	}
	if cfg.WorkerConcurrency > 0 {
		workerOpts = append(workerOpts, webhook.WithWorkerConcurrency(cfg.WorkerConcurrency))
	}
	if cfg.WorkerMaxAttempts > 0 {
		workerOpts = append(workerOpts, webhook.WithMaxAttempts(cfg.WorkerMaxAttempts))
	}
	opts = append(opts, flexitype.WithDeliveryWorker(workerOpts...))
	if cfg.WorkerHTTPTimeout > 0 {
		// A duration, not a client: the delivery client is the SSRF
		// guard, and replacing it here would remove that guard.
		opts = append(opts, flexitype.WithWebhookTimeout(cfg.WorkerHTTPTimeout))
	}
	if cfg.DeadLetterRetention > 0 {
		opts = append(opts, flexitype.WithDeadLetterRetention(cfg.DeadLetterRetention))
	}
	if cfg.ParkedRetention > 0 {
		opts = append(opts, flexitype.WithParkedRetention(cfg.ParkedRetention))
	}
	if cfg.EventRetention > 0 {
		opts = append(opts, flexitype.WithEventRetention(cfg.EventRetention))
	}
	if cfg.WebhookAllowPrivate {
		opts = append(opts, flexitype.WithWebhookAllowPrivate())
	}
	log.Info().Msg("transactional outbox enabled; event delivery API active")
	return opts
}

// featureOptions is the optional features: the time zone, the search index,
// GraphQL federation and media storage.
func featureOptions(cfg *config.Config, log *logger.Logger) ([]flexitype.Option, error) {
	var opts []flexitype.Option
	if cfg.TimeZone != "" {
		// Validated at config load, so this cannot fail here — but handle it
		// rather than discarding an error that would silently leave the
		// deployment on UTC with a day boundary hours away from the one it
		// asked for.
		loc, lerr := time.LoadLocation(cfg.TimeZone)
		if lerr != nil {
			return nil, fmt.Errorf("load timezone %q: %w", cfg.TimeZone, lerr)
		}
		opts = append(opts, flexitype.WithTimeZone(loc))
		log.Info().Str("timezone", cfg.TimeZone).Msg("calendar day resolves in this zone")
	}
	if cfg.EnableSearchIndex {
		opts = append(opts, flexitype.WithSearchIndex())
		log.Info().Msg("search index enabled")
	}
	if cfg.EnableGraphQLFederation {
		opts = append(opts, flexitype.WithGraphQLFederation())
		log.Info().Msg("graphql federation subgraph enabled")
	}
	if cfg.BlobDir != "" {
		store, serr := blob.NewDiskStore(cfg.BlobDir)
		if serr != nil {
			return nil, fmt.Errorf("init blob store: %w", serr)
		}
		opts = append(opts, flexitype.WithBlobStore(store))
		log.Info().Str("dir", cfg.BlobDir).Msg("media storage enabled (local disk)")
	}
	return opts, nil
}

// prepareService migrates the schema when asked, reports schema drift, and
// ensures the environment's webhook subscription.
func prepareService(ctx context.Context, svc *flexitype.Service, cfg *config.Config, log *logger.Logger, envWebhookURL string) error {
	if cfg.MigrateOnStart {
		if err := svc.Migrate(ctx); err != nil {
			return fmt.Errorf("apply migrations: %w", err)
		}
		log.Info().Msg("schema migrations applied")
	}

	// A schema newer than this binary means another generation migrated it.
	// That is supported during a rolling deploy, but it must be visible: an
	// operator debugging a mixed-version fleet should not have to infer it
	// from behaviour.
	if newer, nerr := svc.SchemaDrift(ctx); nerr != nil {
		log.Warn().Err(nerr).Msg("could not compare the database schema version with this binary")
	} else if len(newer) > 0 {
		log.Warn().Ints("versions", newer).
			Msg("the database has schema migrations this binary does not know; another release migrated it " +
				"(expected briefly during a rolling deploy, otherwise this binary is older than the fleet)")
	}

	if envWebhookURL != "" && cfg.EnableOutbox {
		err := svc.EnsureWebhookSubscription(ctx, "env-webhook", envWebhookURL,
			os.Getenv("FLEXITYPE_WEBHOOK_SECRET"))
		if err != nil {
			return fmt.Errorf("bootstrap env webhook subscription: %w", err)
		}
		log.Info().Str("url", envWebhookURL).Msg("event webhook subscription ensured")
	}
	return nil
}

// authenticator is the account source of the API.
func authenticator(ctx context.Context, svc *flexitype.Service, cfg *config.Config, log *logger.Logger) (serviceaccount.Authenticator, error) {
	// Authentication: provisioning mode authenticates against the database
	// (accounts created at runtime via the admin API); otherwise a JSON
	// file is the account source; with neither, auth is disabled
	// (development). A file and provisioning are mutually exclusive.
	var accounts serviceaccount.Authenticator
	switch {
	case cfg.EnableProvisioning:
		accounts = svc.NewAccountLookup(cfg.AuthCacheTTL)
		log.Info().Msg("provisioning enabled; database-backed authentication active")
		// Seed the first admin credential if the store is empty. The token is a
		// permanent superuser credential, so it is written straight to stdout
		// once — never through the structured logger, which fans out to
		// journald / log aggregation where it would be retained and searchable.
		if cfg.BootstrapAdmin {
			if err := bootstrapAdmin(ctx, svc, cfg, log); err != nil {
				return nil, err
			}
		}
	case cfg.ServiceAccountsPath != "":
		fileStore, ferr := serviceaccount.LoadFile(cfg.ServiceAccountsPath)
		if ferr != nil {
			return nil, fmt.Errorf("load service accounts: %w", ferr)
		}
		accounts = fileStore
		log.Info().Str("path", cfg.ServiceAccountsPath).Msg("service accounts loaded")
	default:
		// Reached only when RequireAuth is off (config.Load rejects
		// RequireAuth with no account source before we get here).
		log.Warn().Msg("FLEXITYPE_DEV_INSECURE is set: authentication is DISABLED and the full multi-tenant " +
			"API — including the irreversible admin purge — is served to anonymous callers. " +
			"Configure FLEXITYPE_SERVICE_ACCOUNTS or FLEXITYPE_PROVISIONING and remove FLEXITYPE_DEV_INSECURE " +
			"for any deployment reachable by anything but you")
	}
	return accounts, nil
}

// bootstrapAdmin seeds the first admin credential if the store is empty. The
// token is a permanent superuser credential, so it is written straight to
// stdout once — never through the structured logger, which fans out to
// journald / log aggregation where it would be retained and searchable.
func bootstrapAdmin(ctx context.Context, svc *flexitype.Service, cfg *config.Config, log *logger.Logger) error {
	if cfg.BootstrapAdminToken == "" {
		token, err := svc.BootstrapAdmin(ctx, "default", "bootstrap-admin")
		if err != nil {
			return fmt.Errorf("bootstrap admin: %w", err)
		}
		if token != "" {
			_, _ = fmt.Fprintf(os.Stdout, "bootstrap admin account created — store this token now, it will not be shown again:\n%s\n", token)
		}
		return nil
	}
	// The deployment supplied the credential, so nothing is
	// printed: the operator already has it, and repeating it here
	// would put a permanent superuser token into container logs.
	created, err := svc.BootstrapAdminWithToken(ctx, "default", "bootstrap-admin", cfg.BootstrapAdminToken)
	if err != nil {
		return fmt.Errorf("bootstrap admin from FLEXITYPE_BOOTSTRAP_ADMIN_TOKEN: %w", err)
	}
	if created {
		log.Info().Msg("bootstrap admin account created with the supplied FLEXITYPE_BOOTSTRAP_ADMIN_TOKEN")
	} else {
		log.Info().Msg("bootstrap admin account already exists; FLEXITYPE_BOOTSTRAP_ADMIN_TOKEN was not applied")
	}
	return nil
}

// rateLimiters builds the per-account, per-tenant and pre-authentication
// limiters. A nil limiter is a ceiling that is off.
func rateLimiters(cfg *config.Config, log *logger.Logger) (limiter, tenantLimiter, authLimiter *ratelimit.Limiter) {
	// Both limiters default to a non-zero rate, so the throttled configuration
	// is what a deployment gets without knowing the variables exist. Set either
	// rate to 0 to turn that ceiling off.
	if cfg.RateLimitRPS > 0 {
		limiter = ratelimit.New(cfg.RateLimitRPS, cfg.RateLimitBurst)
		log.Info().Float64("rps", cfg.RateLimitRPS).Int("burst", cfg.RateLimitBurst).
			Msg("per-account rate limiting enabled")
	} else {
		log.Warn().Msg("per-account rate limiting is DISABLED (FLEXITYPE_RATE_LIMIT_RPS=0)")
	}
	if cfg.TenantRateLimitRPS > 0 {
		tenantLimiter = ratelimit.New(cfg.TenantRateLimitRPS, cfg.TenantRateLimitBurst)
		log.Info().Float64("rps", cfg.TenantRateLimitRPS).Int("burst", cfg.TenantRateLimitBurst).
			Msg("per-tenant rate limiting enabled")
	}

	if cfg.AuthRateLimitRPS > 0 {
		authLimiter = ratelimit.New(cfg.AuthRateLimitRPS, cfg.AuthRateLimitBurst)
		log.Info().Float64("rps", cfg.AuthRateLimitRPS).Int("burst", cfg.AuthRateLimitBurst).
			Msg("pre-authentication rate limiting enabled")
	} else {
		log.Warn().Msg("pre-authentication rate limiting is DISABLED (FLEXITYPE_AUTH_RATE_LIMIT_RPS=0): " +
			"a failed credential costs a database round trip and nothing bounds it")
	}
	return limiter, tenantLimiter, authLimiter
}

// apiHandler builds the HTTP handler of the API.
func apiHandler(svc *flexitype.Service, pool *sqlx.DB, cfg *config.Config, log *logger.Logger, accounts serviceaccount.Authenticator) http.Handler {
	healthChecker := health.NewService("flexitype", version)
	healthChecker.RegisterCheckFunc("database", func(ctx context.Context) error {
		return pool.PingContext(ctx)
	})

	var appMetrics *metrics.Metrics
	if cfg.EnableMetrics {
		appMetrics = metrics.New()
		log.Info().Msg("prometheus metrics enabled at /metrics")
	}

	limiter, tenantLimiter, authLimiter := rateLimiters(cfg, log)

	handler, err := svc.NewAPIHandler(flexitype.APIConfig{
		Logger:             log,
		Health:             healthChecker,
		Accounts:           accounts,
		Metrics:            appMetrics,
		EnableProvisioning: cfg.EnableProvisioning,
		RateLimiter:        limiter,
		TenantRateLimiter:  tenantLimiter,
		AuthRateLimiter:    authLimiter,
		// The binary has already refused to boot without an account source
		// unless FLEXITYPE_DEV_INSECURE is set, so reaching here with no
		// accounts is the opt-out having been taken deliberately.
		AllowAnonymous: accounts == nil,
		DisableConsole: !cfg.EnableConsole,
		MaxImportBytes: cfg.MaxImportBytes,
		MaxMediaBytes:  cfg.MaxMediaBytes,
		MediaURLSecret: cfg.MediaURLSecret,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("cannot build the API handler")
	}
	return handler
}

// newServer is the HTTP server of the API.
func newServer(cfg *config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Bound slow-drip request bodies. Upload size is capped separately
		// (media/import/JSON limits), so this only limits how long a body may
		// take to arrive. No WriteTimeout: the events feed (SSE) streams
		// long-lived responses that a write deadline would sever.
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}
}

// registerShutdown builds the shutdown handler and registers every task
// that does not depend on the background loops.
func registerShutdown(cfg *config.Config, log *logger.Logger, server *http.Server, otelShutdown func(context.Context) error, svc *flexitype.Service, pool *sqlx.DB, pubsubClient *pubsub.Client) *shutdown.Handler {
	shutdownHandler := shutdown.New(shutdown.Config{Logger: log, Timeout: cfg.ShutdownTimeout})
	// Drain the server first (90), flush buffered spans while the pool is
	// still up (50), close the database last (10).
	shutdownHandler.RegisterTask(shutdown.Task{
		Name:     "http-server",
		Priority: 90,
		Handler:  server.Shutdown,
	})
	shutdownHandler.RegisterTask(shutdown.Task{
		Name:     "telemetry",
		Priority: 50,
		Handler:  otelShutdown,
	})
	// After the server stops accepting requests (90) and before the pool
	// closes (10): a schema change schedules a rebuild that outlives the
	// request that caused it, and closing the pool underneath it is a torn
	// write waiting to happen.
	shutdownHandler.RegisterTask(shutdown.Task{
		Name:     "background-work",
		Priority: 20,
		Handler:  svc.Drain,
	})
	shutdownHandler.RegisterTask(shutdown.Task{
		Name:     "database",
		Priority: 10,
		Handler:  func(context.Context) error { return pool.Close() },
	})
	if pubsubClient != nil {
		// After the relay stops (60): no publishes remain in flight.
		shutdownHandler.RegisterTask(shutdown.Task{
			Name:     "pubsub",
			Priority: 40,
			Handler:  func(context.Context) error { return pubsubClient.Close() },
		})
	}
	return shutdownHandler
}

// startBackgroundLoops starts the outbox relay, the delivery worker, the
// pruner and the change-set scheduler that this process runs, and registers
// their shutdown.
func startBackgroundLoops(ctx context.Context, svc *flexitype.Service, cfg *config.Config, log *logger.Logger, shutdownHandler *shutdown.Handler) {
	// The outbox relay, delivery worker and pruner drain committed events
	// to hooks. On shutdown (priority 60, before pub/sub at 40 and the
	// pool at 10) we cancel their context and wait for them to fully stop,
	// so no publish or query fires against an already-closed client.
	//
	// Which of them THIS process runs is configurable, so an API tier and a
	// worker tier can be scaled, autoscaled and drained separately from one
	// image. All default to true, so a single-process deployment is unchanged.
	// No leader election is involved: every loop claims work with a lease and
	// FOR UPDATE SKIP LOCKED, so any number of replicas may run one.
	relayCtx, relayCancel := context.WithCancel(ctx)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		svc.RunOutboxRelay(relayCtx, flexitype.DeliveryLoops{
			Relay:  cfg.RunRelay,
			Worker: cfg.RunDeliveryWorker,
			Pruner: cfg.RunPruner,
		})
	}()
	shutdownHandler.RegisterTask(shutdown.Task{
		Name:     "outbox-relay",
		Priority: 60,
		Handler: func(ctx context.Context) error {
			relayCancel()
			select {
			case <-relayDone:
			case <-ctx.Done():
			}
			return nil
		},
	})
	log.Info().
		Bool("relay", cfg.RunRelay).
		Bool("delivery_worker", cfg.RunDeliveryWorker).
		Bool("pruner", cfg.RunPruner).
		Bool("scheduler", cfg.RunScheduler).
		Msg("background loops")

	// Publish approved change-sets whose scheduled time has arrived.
	if cfg.RunScheduler {
		go svc.RunChangeSetScheduler(relayCtx, time.Minute)
	}
}
