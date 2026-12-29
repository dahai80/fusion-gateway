package insights

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	persistpg "github.com/fusion-gateway/fusion-gateway/internal/persist/pg"
)

func newIsolatedInsightsDB(t *testing.T) (context.Context, *pgxpool.Pool, *Service) {
	t.Helper()
	dsn := os.Getenv("FUSION_GW_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("isolated PostgreSQL not configured")
	}
	if strings.Contains(dsn, "host=/") && !strings.Contains(dsn, "host=/private/tmp/") && !strings.Contains(dsn, "host=/tmp/") {
		t.Fatalf("isolated PostgreSQL must use a loopback or temporary socket DSN")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	name := "fusion_insights_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.Database = name
	cfg.MaxConns = 4
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "10s"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	databaseDSN := fmt.Sprintf("host='%s' port=%d user='%s' password='%s' dbname='%s' sslmode=disable",
		strings.ReplaceAll(cfg.ConnConfig.Host, "'", "\\'"), cfg.ConnConfig.Port,
		strings.ReplaceAll(cfg.ConnConfig.User, "'", "\\'"), strings.ReplaceAll(cfg.ConnConfig.Password, "'", "\\'"), name)
	persistenceConfig := config.PersistenceConfig{}
	persistenceConfig.Postgres.MaxOpenConns = 4
	persistenceConfig.Postgres.MaxIdleConns = 1
	persistenceConfig.Postgres.ConnTimeoutSecs = 5
	sink, err := persistpg.New(persistenceConfig, databaseDSN)
	require.NoError(t, err)
	service := &Service{pool: pool}
	t.Cleanup(func() {
		service.Close()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		require.NoError(t, sink.Close(closeCtx))
		_, dropErr := admin.Exec(closeCtx, "DROP DATABASE "+name+" WITH (FORCE)")
		require.NoError(t, dropErr)
		admin.Close()
	})
	for _, table := range []string{"fg_request_logs", "fg_request_payloads", "fg_stream_chunks"} {
		_, err = pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s_default PARTITION OF %s DEFAULT`, table, table))
		require.NoError(t, err)
	}
	t.Logf("provisioned isolated PostgreSQL database %s", name)
	return ctx, pool, service
}

func TestIsolatedPostgresHarness_IndependentDatabases(t *testing.T) {
	ctx, first, _ := newIsolatedInsightsDB(t)
	_, second, _ := newIsolatedInsightsDB(t)
	var marker int
	require.NoError(t, first.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs").Scan(&marker))
	_, err := first.Exec(ctx, "INSERT INTO fg_request_logs (ts, id, request_id, endpoint, request_type, model, backend, backend_type, status_code, is_success, is_stream) VALUES (now(), '00000000-0000-0000-0000-000000000001', 'isolation-a', '/v1/chat/completions', 'chat', 'm', 'b', 'local', 200, true, false)")
	require.NoError(t, err)
	require.NoError(t, second.QueryRow(ctx, "SELECT count(*) FROM fg_request_logs").Scan(&marker))
	require.Zero(t, marker)
}

func TestIsolatedPostgresScript_DoesNotReadProductionDSN(t *testing.T) {
	script, err := os.ReadFile("../../scripts/test-postgres-isolated.sh")
	require.NoError(t, err)
	require.NotContains(t, string(script), "FUSION_GW_PG_DSN")
	require.Contains(t, string(script), "FUSION_GW_TEST_POSTGRES_DSN")
	require.Contains(t, string(script), "listen_addresses = '127.0.0.1'")
}
