package insights

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestServiceQueryExecutorKeepsProductionPool(t *testing.T) {
	pool := &pgxpool.Pool{}
	service := &Service{pool: pool}
	require.Same(t, pool, service.queries())
}
