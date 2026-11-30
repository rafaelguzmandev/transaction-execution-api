// Command api runs the Transaction Execution API. main only wires: it reads
// the configuration, builds the adapters and use cases, serves HTTP and
// shuts down in order on SIGINT or SIGTERM.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/httpapi"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/postgres"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/provider"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/application"
	"github.com/rafaelguzmandev/transaction-execution-api/internal/domain"
)

const (
	// http.Server timeouts (plan §6). ReadTimeout bounds reading the whole
	// request and is part of the budget that must fit in WriteTimeout, which
	// must stay below SHUTDOWN_TIMEOUT (plan §8, checkTimeBudget):
	// 5 s + 4.075 s + 5 s + 0.5 s = 14.575 s < 15 s < 20 s with the defaults.
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 5 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 60 * time.Second

	// readinessTimeout bounds the database ping of GET /readyz, so a hung
	// database answers 503 before the probe itself times out.
	readinessTimeout = time.Second

	// migrateTimeout bounds applying the migrations at startup.
	migrateTimeout = 30 * time.Second

	// dbConnectTimeout bounds opening one database connection when
	// DATABASE_URL sets no connect_timeout (pgx has none by default). Each
	// INSERT attempt after the provider call may need a new connection, so
	// three of them plus their backoffs must fit in SaveDeadline (ADR-0005).
	dbConnectTimeout = time.Second
)

func main() {
	ctx, stop := shutdownSignals()
	defer stop()

	if err := run(ctx, stop, os.Getenv, os.Stdout); err != nil {
		slog.New(slog.NewJSONHandler(os.Stderr, nil)).Error("api stopped with error", "error", err)
		stop()
		os.Exit(1)
	}
}

// shutdownSignals returns a context cancelled by the first SIGINT/SIGTERM.
// Its stop restores the default handling of both signals; serve calls it as
// soon as the shutdown starts, so a second signal kills the process (L-01).
func shutdownSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// run wires the service and serves until ctx is cancelled; stopSignals is
// the stop of shutdownSignals. The deferred pool.Close runs only after
// serve returns, that is, after the graceful shutdown waited for the
// in-flight handlers and their INSERTs (S-25).
func run(ctx context.Context, stopSignals func(), getenv func(string) string, stdout io.Writer) error {
	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))

	pool, err := openPool(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		// Close blocks until every acquired connection is released.
		pool.Close()
		logger.Info("database pool closed")
	}()

	if cfg.MigrateOnStart {
		if err := migrate(ctx, pool); err != nil {
			return err
		}
		logger.Info("migrations applied")
	}

	client, err := provider.NewClient(provider.Config{
		BaseURL:    cfg.ProviderBaseURL,
		Timeout:    cfg.ProviderTimeout,
		MaxRetries: cfg.ProviderMaxRetries,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("provider client: %w", err)
	}
	// The breaker wraps the client's whole call, connection retry included.
	gateway, err := provider.NewBreaker(client, provider.BreakerConfig{
		FailureRatio: cfg.BreakerFailureRatio,
		OpenTimeout:  cfg.BreakerOpenTimeout,
		Logger:       logger,
	})
	if err != nil {
		return fmt.Errorf("provider circuit breaker: %w", err)
	}

	repo := postgres.NewTransactionRepository(pool)
	clock := systemClock{}
	exec := application.NewExecute(gateway, repo, clock, uuidV7Generator{}, domain.DefaultPolicy(), providerDeadline(cfg))
	list := application.NewList(repo, application.ListTimeout)

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	}
	logger.Info("listening", "addr", ln.Addr().String())

	srv := newServer(newHandler(exec, list, pool, clock, logger))
	return serve(ctx, srv, ln, cfg.ShutdownTimeout, stopSignals, logger)
}

// openPool creates the pgx pool. It connects lazily: an unreachable
// database shows up in /readyz (or in the migrations), not here.
func openPool(ctx context.Context, cfg config) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		// The parse error may quote the DSN, password included.
		return nil, errors.New("DATABASE_URL: invalid PostgreSQL connection string")
	}
	poolCfg.MaxConns = cfg.DBMaxConns
	if poolCfg.ConnConfig.ConnectTimeout == 0 {
		poolCfg.ConnConfig.ConnectTimeout = dbConnectTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("open database pool: %w", err)
	}
	return pool, nil
}

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()
	if err := postgres.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate on start: %w", err)
	}
	return nil
}

// providerDeadline is the safety-net deadline of the whole provider call
// (application.NewExecute): exactly the client's worst case, the bound
// checkTimeBudget assumes, so the enforced deadline is the checked one. It
// adds no margin because it does not need to lose the race: each attempt's
// context derives from this one, so whichever deadline fires first, the
// client sees the same context.DeadlineExceeded and classifies it the same.
func providerDeadline(cfg config) time.Duration {
	return provider.WorstCase(cfg.ProviderTimeout, cfg.ProviderMaxRetries)
}

// newHandler registers every route. /transactions goes to the API, which
// matches the methods itself; the probes are outside its access log so that
// they do not flood it. Every response, probes and 404s included, still
// carries an X-Request-Id (E-07).
func newHandler(exec httpapi.Executor, list httpapi.Lister, db httpapi.Pinger, clock application.Clock, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/transactions", httpapi.New(exec, list, clock, logger))
	mux.HandleFunc("GET /healthz", httpapi.Liveness)
	mux.Handle("GET /readyz", httpapi.Readiness(db, readinessTimeout, logger))
	return httpapi.WithRequestID(mux)
}

// newServer returns the HTTP server with the timeouts of NFR-04. Request
// contexts are not tied to the shutdown signal: Shutdown lets handlers
// finish instead of cancelling them.
func newServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
}

// serve runs srv on ln until ctx is cancelled, then shuts down gracefully:
// it stops accepting connections and waits up to shutdownTimeout for the
// active handlers. If they outlive the timeout, the remaining connections
// are closed and the error is returned, never swallowed.
//
// stopSignals runs before the shutdown starts: from then on a second
// SIGTERM gets the default action and kills the process, the operator's
// way out of a shutdown that hangs (L-01).
func serve(ctx context.Context, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, stopSignals func(), logger *slog.Logger) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		// Serve stopped on its own: nothing called Shutdown yet.
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	stopSignals()

	logger.Info("shutdown started", "timeout", shutdownTimeout.String())
	// A fresh context: ctx is already cancelled.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown timed out; closing active connections", "error", err)
		return errors.Join(fmt.Errorf("graceful shutdown: %w", err), srv.Close())
	}
	// Shutdown made Serve return ErrServerClosed; anything else is real.
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	logger.Info("shutdown complete")
	return nil
}
