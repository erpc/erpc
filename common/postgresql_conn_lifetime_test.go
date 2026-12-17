package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgreSQLConnectorConfig_ConnLifetimeDefaults(t *testing.T) {
	t.Run("defaults keep the previous hard-coded pool limits", func(t *testing.T) {
		pg := &PostgreSQLConnectorConfig{ConnectionUri: "postgres://u:p@db:5432/x"}
		require.NoError(t, pg.SetDefaults(connectorScopeCache))
		assert.Equal(t, Duration(5*time.Hour), pg.MaxConnLifetime)
		assert.Equal(t, Duration(30*time.Minute), pg.MaxConnIdleTime)
	})

	t.Run("explicit values are preserved", func(t *testing.T) {
		pg := &PostgreSQLConnectorConfig{
			ConnectionUri:   "postgres://u:p@db:5432/x",
			MaxConnLifetime: Duration(9 * time.Minute),
			MaxConnIdleTime: Duration(4 * time.Minute),
		}
		require.NoError(t, pg.SetDefaults(connectorScopeCache))
		assert.Equal(t, Duration(9*time.Minute), pg.MaxConnLifetime)
		assert.Equal(t, Duration(4*time.Minute), pg.MaxConnIdleTime)
	})
}
