package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/sqlcheck"
)

func TestCLISubcommandValidation(t *testing.T) {
	t.Run("no_args", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		require.Equal(t, 2, run(t.Context(), nil, &out, &errBuf))
		require.Contains(t, errBuf.String(), "tabula check")
		require.Contains(t, errBuf.String(), "tabula check-rls")
	})

	t.Run("help", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		require.Equal(t, 0, run(t.Context(), []string{"--help"}, &out, &errBuf))
		require.Contains(t, out.String(), "tabula check")
		require.Contains(t, out.String(), "tabula check-rls")
	})

	t.Run("missing_dsn", func(t *testing.T) {
		t.Setenv("TABULA_DSN", "")
		var out, errBuf bytes.Buffer
		require.Equal(t, 2, run(t.Context(), []string{"check", "--snapshot", "a.sql"}, &out, &errBuf))
		require.Contains(t, errBuf.String(), "--dsn")
	})

	t.Run("missing_snapshot", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		require.Equal(t, 2, run(t.Context(), []string{"check", "--dsn", "postgres://localhost/x"}, &out, &errBuf))
		require.Contains(t, errBuf.String(), "--snapshot")
	})

	t.Run("missing_v2_statement_marker", func(t *testing.T) {
		raw := sqlcheck.RenderSnapshot([]tabula.Definition{{Name: "items", Statements: map[string]string{"get": "-- lead\nSELECT 1"}}})
		marker := regexp.MustCompile(`(?m)^--tabula:statement-lines \d+ checksum:[0-9a-f]{8}\n`)
		require.Len(t, marker.FindAllString(raw, -1), 1)
		damaged := marker.ReplaceAllString(raw, "")
		require.True(t, strings.HasPrefix(damaged, "--tabula:snapshot 2\n"))
		dir := t.TempDir()
		for name, content := range map[string]string{"intact.sql": raw, "damaged.sql": damaged} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
		}
		var out, errBuf bytes.Buffer
		require.Equal(t, 2, run(t.Context(), []string{"check", "--dsn", "invalid", "--snapshot", filepath.Join(dir, "damaged.sql")}, &out, &errBuf))
		require.Contains(t, errBuf.String(), "parse snapshot")
		require.Contains(t, errBuf.String(), "missing statement line count")
		out.Reset()
		errBuf.Reset()
		require.NotEqual(t, 0, run(t.Context(), []string{"check", "--dsn", "invalid", "--snapshot", filepath.Join(dir, "intact.sql")}, &out, &errBuf))
		require.NotContains(t, errBuf.String(), "parse snapshot")
	})

	t.Run("empty_snapshot_file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.sql")
		require.NoError(t, os.WriteFile(path, []byte("-- header only\n"), 0o600))
		var out, errBuf bytes.Buffer
		require.Equal(t, 2, run(t.Context(), []string{"check", "--dsn", "postgres://localhost/x", "--snapshot", path}, &out, &errBuf))
		require.Contains(t, errBuf.String(), "contains no statements")
	})
}

func TestCommandHelp(t *testing.T) {
	const privateDSN = "private-connection-value"
	t.Setenv("TABULA_DSN", privateDSN)
	for _, c := range commands() {
		t.Run(c.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			require.Equal(t, 0, run(t.Context(), []string{c.name, "-h"}, &out, &diag))
			require.Contains(t, diag.String(), "Usage of "+c.name+":")
			require.NotContains(t, diag.String(), privateDSN)
			diag.Reset()
			require.Equal(t, 2, run(t.Context(), []string{c.name, "--unknown-option"}, &out, &diag))
			require.NotContains(t, diag.String(), privateDSN)
		})
	}
}
