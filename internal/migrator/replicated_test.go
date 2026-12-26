package migrator

import (
	"io"
	"io/fs"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readClickHouseMigration(t *testing.T, prefix string, replicated bool, name string) string {
	t.Helper()
	src := newDeploymentSource(chMigrations, "migrations/clickhouse", prefix, replicated)
	f, err := src.Open(name)
	require.NoError(t, err)
	defer f.Close()
	content, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(content)
}

func TestClickHouseMigrations_ReplicatedEngine(t *testing.T) {
	t.Parallel()

	t.Run("default creates ReplacingMergeTree tables", func(t *testing.T) {
		sql := readClickHouseMigration(t, "", false, "000001_init.up.sql")
		assert.Equal(t, 2, strings.Count(sql, "ENGINE = ReplacingMergeTree\n"))
		assert.NotContains(t, sql, "Replicated")
		assert.NotContains(t, sql, "{replicated}")
	})

	t.Run("replicated creates ReplicatedReplacingMergeTree tables", func(t *testing.T) {
		sql := readClickHouseMigration(t, "dp_", true, "000001_init.up.sql")
		assert.Equal(t, 2, strings.Count(sql, "ENGINE = ReplicatedReplacingMergeTree\n"))
		assert.Contains(t, sql, "CREATE TABLE IF NOT EXISTS dp_events")
		assert.NotContains(t, sql, "{replicated}")
		assert.NotContains(t, sql, "{deployment_prefix}")
	})

	t.Run("no migration keeps a placeholder", func(t *testing.T) {
		entries, err := fs.ReadDir(chMigrations, "migrations/clickhouse")
		require.NoError(t, err)
		for _, e := range entries {
			sql := readClickHouseMigration(t, "dp_", true, e.Name())
			assert.NotContains(t, sql, "{", e.Name())
		}
	})
}

func TestMigrator_ClickHouseMigrationsTableEngine(t *testing.T) {
	t.Parallel()

	opts := MigrationOpts{CH: MigrationOptsCH{Addr: "localhost:9000", Database: "outpost"}}
	assert.Contains(t, opts.databaseURL(), "x-migrations-table-engine=MergeTree")

	opts.CH.Replicated = true
	assert.Contains(t, opts.databaseURL(), "x-migrations-table-engine=ReplicatedMergeTree")
}
