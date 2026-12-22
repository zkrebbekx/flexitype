// The flexitype standalone service: the composition root wiring the
// PostgreSQL pool, usecase factory, event hooks, service-account auth and
// the REST API behind OpenTelemetry tracing, health endpoints and graceful
// shutdown (docs in README.md).
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"

	"github.com/zkrebbekx/flexitype"
	"github.com/zkrebbekx/flexitype/internal/config"
	"github.com/zkrebbekx/flexitype/internal/telemetry"
	"github.com/zkrebbekx/flexitype/internal/xerr"
	"github.com/zkrebbekx/flexitype/pkg/logger"
	"github.com/zkrebbekx/flexitype/pkg/serviceaccount"
	"github.com/zkrebbekx/flexitype/pkg/ulid"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errReadyz = errors.New("readyz")
)

// version is the service's reported version (health + traces). It is
// stamped at build time via -ldflags "-X main.version=$(git describe)";
// "dev" is the unstamped default for `go run` / `go build`.
var version = "dev"

func main() {
	// The container image is distroless: this binary is the only executable
	// in it, so it is also what the image's HEALTHCHECK runs. Without this
	// subcommand the image could declare no health check at all, and an
	// orchestrator reading image metadata treated a process that was up but
	// not serving as healthy.
	// A valid bootstrap token, printed for a manifest author to store in a
	// secret manager. It is generated here rather than by hand because a token
	// is `ft_<ULID>_<secret>`: both halves have a form, and a hand-written one
	// is refused at boot rather than at first use.
	if len(os.Args) > 1 && os.Args[1] == "bootstrap-token" {
		token, err := mintBootstrapToken()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(token)
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := healthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	log := logger.New(logger.Config{
		Level:  os.Getenv("FLEXITYPE_LOG_LEVEL"),
		Format: os.Getenv("FLEXITYPE_LOG_FORMAT"),
	})
	if err := run(log); err != nil {
		log.Fatal().Err(err).Msg("application error")
	}
}

// mintBootstrapToken builds a credential in the same form the service mints,
// so FLEXITYPE_BOOTSTRAP_ADMIN_TOKEN can be generated before anything runs.
func mintBootstrapToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate secret: %w", err)
	}
	return serviceaccount.MintToken(ulid.New().String(), base64.RawURLEncoding.EncodeToString(buf)), nil
}

// healthcheck probes the local /readyz endpoint and reports failure through
// the exit code.
//
// Readiness rather than liveness: "can this instance take traffic" is the
// question an orchestrator is asking, and it covers the database as well as
// the process.
func healthcheck() error {
	port := 8080
	if v := os.Getenv("FLEXITYPE_PORT"); v != "" {
		p, err := strconv.ParseUint(v, 10, 16)
		if err != nil {
			return fmt.Errorf("FLEXITYPE_PORT %q is not a port number: %w", v, err)
		}
		port = int(p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	target := url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), Path: "/readyz"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("readyz: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return xerr.New(errReadyz, "readyz: status %d", resp.StatusCode)
	}
	return nil
}

func run(log *logger.Logger) error {
	ctx := context.Background()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.DBAllowPlaintext {
		// Said separately from the authentication warning below, because the
		// two are separate decisions. A deployment that allows plaintext
		// Postgres over a container network still authenticates every request.
		log.Warn().Msg("unencrypted database connections to a non-loopback host are permitted " +
			"(FLEXITYPE_DB_ALLOW_PLAINTEXT or FLEXITYPE_DEV_INSECURE): credentials and data " +
			"cross that network in the clear")
	}

	// Tracing first so the handlers below pick up the global provider.
	// No-op unless OTEL_EXPORTER_OTLP_ENDPOINT is set; export is batched
	// and never blocks serving.
	otelShutdown, err := telemetry.Init(ctx, "flexitype", version)
	if err != nil {
		return fmt.Errorf("init telemetry: %w", err)
	}

	pool, err := connectDB(cfg.Database)
	if err != nil {
		return err
	}

	envWebhookURL := os.Getenv("FLEXITYPE_WEBHOOK_URL")
	opts, pubsubClient, err := serviceOptions(ctx, &cfg, log, envWebhookURL)
	if err != nil {
		return err
	}
	svc := flexitype.New(pool, opts...)
	err = prepareService(ctx, svc, &cfg, log, envWebhookURL)
	if err != nil {
		return err
	}
	accounts, err := authenticator(ctx, svc, &cfg, log)
	if err != nil {
		return err
	}
	handler := apiHandler(svc, pool, &cfg, log, accounts)
	server := newServer(&cfg, handler)
	shutdownHandler := registerShutdown(&cfg, log, server, otelShutdown, svc, pool, pubsubClient)
	startBackgroundLoops(ctx, svc, &cfg, log, shutdownHandler)

	errCh := make(chan error, 1)
	go func() {
		log.Info().Int("port", cfg.Port).Msg("flexitype listening")
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		if err := <-errCh; err != nil {
			log.Error().Err(err).Msg("server error")
			cancel()
		}
	}()

	shutdownHandler.Wait(serveCtx)
	return nil
}

// connectDB opens and verifies the PostgreSQL pool.
func connectDB(cfg config.Database) (*sqlx.DB, error) {
	pool, err := sqlx.Connect("postgres", cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	pool.SetMaxOpenConns(cfg.MaxOpenConns)
	pool.SetMaxIdleConns(cfg.MaxIdleConns)
	pool.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	return pool, nil
}
