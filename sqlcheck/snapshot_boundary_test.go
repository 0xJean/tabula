package sqlcheck

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

func TestSnapshotV2RequiresEveryBoundary(t *testing.T) {
	want := []tabula.Definition{
		{Name: "items", Statements: map[string]string{"get": "-- lead\nSELECT 1", "next": "SELECT 2"}},
		{Name: "notes", Statements: map[string]string{"list": "SELECT 3"}},
	}
	raw := RenderSnapshot(want)
	require.True(t, strings.HasPrefix(raw, snapshotHeader))
	got, err := ParseSnapshot(raw)
	require.NoError(t, err)
	require.Equal(t, want, got)
	for _, def := range want {
		for key, query := range def.Statements {
			t.Run(def.Name+"/"+key, func(t *testing.T) {
				name := "-- " + key + "\n"
				marker := name + statementHeader(query) + "\n"
				require.Contains(t, raw, marker)
				got, err := ParseSnapshot(strings.Replace(raw, marker, name, 1))
				require.Error(t, err)
				require.Nil(t, got)
			})
		}
	}
}

func TestSnapshotLegacyRoundTrip(t *testing.T) {
	const legacy = "\n-- items\n-- get\n--tabula:statement-lines 3\nSELECT 1;\n-- next\nSELECT 42;\n"
	got, err := ParseSnapshot(legacy)
	require.NoError(t, err)
	require.Equal(t, []tabula.Definition{{Name: "items", Statements: map[string]string{
		"get":  "--tabula:statement-lines 3\nSELECT 1",
		"next": "SELECT 42",
	}}}, got)
	require.Equal(t, legacy, RenderSnapshot(got))
}
