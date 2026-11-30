//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/rafaelguzmandev/transaction-execution-api/internal/adapters/postgres"
)

// testPool is shared by every test of the package: starting PostgreSQL once
// keeps the suite fast, and each test calls resetTable to start clean. Tests
// in this package therefore do not use t.Parallel.
var testPool *pgxpool.Pool

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

// run exists so the deferred cleanups execute before os.Exit.
func run(m *testing.M) int {
	ctx := context.Background()

	ctr, err := tcpostgres.Run(ctx, "postgres:17-alpine",
		tcpostgres.WithDatabase("transactions"),
		tcpostgres.WithUsername("app"),
		tcpostgres.WithPassword("app"),
		tcpostgres.BasicWaitStrategies(),
	)
	if err != nil {
		log.Printf("start postgres container: %v", err)
		return 1
	}
	defer func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			log.Printf("terminate postgres container: %v", err)
		}
	}()

	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		log.Printf("connection string: %v", err)
		return 1
	}
	testPool, err = pgxpool.New(ctx, dsn)
	if err != nil {
		log.Printf("open pool: %v", err)
		return 1
	}
	defer testPool.Close()

	migrateCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := postgres.Migrate(migrateCtx, testPool); err != nil {
		log.Printf("migrate: %v", err)
		return 1
	}
	return m.Run()
}

// resetTable empties the table so each test starts from a known state.
func resetTable(t *testing.T) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), "TRUNCATE transactions"); err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

// uuidN returns a valid, deterministic UUID whose text order matches n, so
// tests can predict the id DESC tiebreaker.
func uuidN(n int) string {
	return fmt.Sprintf("01900000-0000-7000-8000-%012d", n)
}
