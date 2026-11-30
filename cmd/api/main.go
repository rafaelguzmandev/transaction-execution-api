// Command api runs the Transaction Execution API.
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
	// The request budget must fit in WriteTimeout (see checkTimeBudget).
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 5 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 60 * time.Second

	readinessTimeout = time.Second
	migrateTimeout   = 30 * time.Second
	// pgx has no connect timeout by default; three connects must fit in SaveDeadline.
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

func shutdownSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// run wires the service and serves until ctx is cancelled. The pool closes
// only after serve has drained the in-flight handlers.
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

func openPool(ctx context.Context, cfg config) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		// The parse error may quote the password.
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

func providerDeadline(cfg config) time.Duration {
	return provider.WorstCase(cfg.ProviderTimeout, cfg.ProviderMaxRetries)
}

// newHandler registers the routes; probes stay out of the access log.
func newHandler(exec httpapi.Executor, list httpapi.Lister, db httpapi.Pinger, clock application.Clock, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/transactions", httpapi.New(exec, list, clock, logger))
	mux.HandleFunc("GET /healthz", httpapi.Liveness)
	mux.Handle("GET /readyz", httpapi.Readiness(db, readinessTimeout, logger))
	return httpapi.WithRequestID(mux)
}

func newServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
}

// serve runs srv until ctx is cancelled, then shuts down gracefully.
// stopSignals runs first so a second SIGTERM kills the process.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, shutdownTimeout time.Duration, stopSignals func(), logger *slog.Logger) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	stopSignals()

	logger.Info("shutdown started", "timeout", shutdownTimeout.String())
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown timed out; closing active connections", "error", err)
		return errors.Join(fmt.Errorf("graceful shutdown: %w", err), srv.Close())
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	logger.Info("shutdown complete")
	return nil
}
