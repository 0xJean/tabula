package sqlcheck

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

func TestSnapshotLegacyMarker(t *testing.T) {
	legacy := "\n-- items\n-- get\n--tabula:statement-lines 3\nSELECT 1;\n-- next\nSELECT 42;\n"
	want := []tabula.Definition{{Name: "items", Statements: map[string]string{"get": "--tabula:statement-lines 3\nSELECT 1", "next": "SELECT 42"}}}
	got, err := ParseSnapshot(legacy)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, legacy, RenderSnapshot(got))
	got, err = ParseSnapshot("-- items\n-- get\nSELECT 'a\r\r\nb';\n")
	require.NoError(t, err)
	require.Equal(t, "SELECT 'a\r\nb'", got[0].Statements["get"])
}

func TestSnapshotV2RequiresEveryBoundary(t *testing.T) {
	want := []tabula.Definition{
		{Name: "items", Statements: map[string]string{"first": "SELECT 0", "get": "-- lead\nSELECT 1", "next": "SELECT 2"},
			StatementQueries: map[string]string{"get": "detail"}},
		{Name: "notes", Statements: map[string]string{"list": "SELECT 3"}},
	}
	raw := RenderSnapshot(want, "Review copy", "Generated SQL")
	got, err := ParseSnapshot(raw)
	require.NoError(t, err)
	require.Equal(t, want, got)
	for _, def := range want {
		for key, query := range def.Statements {
			t.Run(key, func(t *testing.T) {
				marker := statementHeader(query) + "\n"
				require.Contains(t, raw, "-- "+key+"\n"+marker)
				damaged := strings.Replace(raw, marker, "", 1)
				got, err := ParseSnapshot(damaged)
				require.Error(t, err, "silently parsed as %v", got)
				require.Nil(t, got)
			})
		}
	}
	require.Regexp(t, `(?m)^--tabula:statement-lines 2 checksum:[0-9a-f]{8}$`, raw)
	for _, damaged := range []string{
		strings.Replace(raw, "checksum:", "", 1),
		strings.TrimSuffix(raw, statementHeader("SELECT 3")+"\nSELECT 3;\n"),
		snapshotHeader,
		snapshotHeader + "\n-- items\n",
	} {
		_, err = ParseSnapshot(damaged)
		require.Error(t, err)
	}
}

func TestSnapshotWithoutVersionKeepsLegacyOwnership(t *testing.T) {
	raw := RenderSnapshot([]tabula.Definition{{Name: "items", Statements: map[string]string{"get": "-- lead\nSELECT 1"}}})
	require.True(t, strings.HasPrefix(raw, snapshotHeader))
	legacy := regexp.MustCompile(`(?m)^--tabula:statement-lines .*\n`).ReplaceAllString(strings.TrimPrefix(raw, snapshotHeader), "")
	require.Equal(t, "\n-- items\n-- get\n-- lead\nSELECT 1;\n", legacy)
	got, err := ParseSnapshot(legacy)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "get", got[0].Name)
	require.Equal(t, map[string]string{"lead": "SELECT 1"}, got[0].Statements)
	_, err = ParseSnapshot(snapshotHeader + legacy)
	require.ErrorContains(t, err, "missing statement line count")
}

func TestSnapshotRejectsDamagedCounts(t *testing.T) {
	for _, tc := range []struct{ name, sql, count string }{
		{"missing", "SELECT 1\n-- second\nUNION SELECT 2", ""},
		{"oversized", "SELECT 1\n-- second\nUNION SELECT 2", "5"},
		{"literal", "SELECT 'a;\n-- second\nb'", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := []tabula.Definition{{Name: "items", Statements: map[string]string{"get": tc.sql, "next": "SELECT 42"}}}
			raw := RenderSnapshot(want, "Review copy")
			got, err := ParseSnapshot(strings.ReplaceAll(raw, "\n", "\r\n"))
			require.NoError(t, err)
			require.Equal(t, want, got)
			damaged := strings.Replace(raw, "--tabula:statement-lines 3", "--tabula:statement-lines "+tc.count, 1)
			require.NotEqual(t, raw, damaged)
			_, err = ParseSnapshot(damaged)
			require.Error(t, err)
		})
	}
}

func TestRenderSnapshotAndFirstDifference(t *testing.T) {
	defs := []tabula.Definition{
		{Name: "public.b", Statements: map[string]string{"z": "SELECT 2", "a": "SELECT 1"}},
		{Name: "public.a", Statements: map[string]string{"get": "SELECT * FROM public.a WHERE id = $1"}},
	}
	got := RenderSnapshot(defs, "header line 1", "header line 2")
	want := "-- header line 1\n-- header line 2\n" +
		"\n-- public.a\n-- get\nSELECT * FROM public.a WHERE id = $1;\n" +
		"\n-- public.b\n-- a\nSELECT 1;\n-- z\nSELECT 2;\n"
	require.Equal(t, want, got)
	require.Empty(t, FirstDifference(want, got))
	require.Equal(t, "- line a\n+ line b", FirstDifference("same\nline a", "same\nline b"))
}

func TestCheckSchemaColumns(t *testing.T) {
	families := DefaultTypeFamilies()
	def := tabula.Definition{
		Name: "public.items",
		Columns: []tabula.DefinedColumn{
			{Name: "id", GoType: "int64"},
			{Name: "name", GoType: "string"},
			{Name: "note", GoType: "*string", Nullable: true},
		},
	}

	okInstalled := map[string]ColumnInfo{
		"id":   {DataType: "bigint", Nullable: false},
		"name": {DataType: "text", Nullable: false},
		"note": {DataType: "text", Nullable: true},
	}
	require.Empty(t, CheckSchemaColumns(def, okInstalled, families))
	require.Equal(t, []string{"public.items: table not installed"}, CheckSchemaColumns(def, nil, families))

	badInstalled := map[string]ColumnInfo{
		"id":   {DataType: "text", Nullable: false},
		"name": {DataType: "text", Nullable: true},
	}
	failures := CheckSchemaColumns(def, badInstalled, families)
	require.Len(t, failures, 3)
	require.Contains(t, failures[0], "public.items.id: Go type int64 expects")
	require.Contains(t, failures[1], "public.items.name: schema is nullable")
	require.Contains(t, failures[2], "public.items.note: column missing from schema")
}

func TestCollectPrivilegeNeeds(t *testing.T) {
	needs, empty := CollectPrivilegeNeeds([]tabula.Definition{
		{
			Name: "public.items",
			Privileges: []tabula.DefinedPrivilege{
				{Table: "public.items", Privilege: "SELECT", Columns: []string{"id", "name"}},
				{Table: "public.items", Privilege: "USAGE", Sequence: "id"},
			},
		},
		{Name: "public.empty"},
	})
	require.Equal(t, []string{"public.empty"}, empty)
	require.True(t, needs.Columns["public.items"]["SELECT"]["id"])
	require.True(t, needs.Columns["public.items"]["SELECT"]["name"])
	require.Equal(t, [][2]string{{"public.items", "id"}}, needs.Sequences)
}

func TestParseSnapshotRoundTrip(t *testing.T) {
	want := []tabula.Definition{
		{
			Name: "public.alpha",
			Statements: map[string]string{
				"get":    "SELECT id, code FROM public.alpha WHERE id = $1",
				"upsert": "INSERT INTO public.alpha (id, code)\nVALUES ($1, $2)\nON CONFLICT (id) DO NOTHING",
			},
		},
		{
			Name: "public.beta",
			Statements: map[string]string{
				"list": "SELECT id FROM public.beta WHERE true",
			},
		},
	}

	rendered := RenderSnapshot(want, "Generated by sqlcheck.", "Do not edit by hand.")
	got, err := ParseSnapshot(rendered)
	require.NoError(t, err)
	require.Equal(t, want, got)

	noHeader := RenderSnapshot(want)
	got2, err := ParseSnapshot(noHeader)
	require.NoError(t, err)
	require.Equal(t, want, got2)

	_, err = ParseSnapshot("SELECT 1;\n")
	require.ErrorContains(t, err, "unexpected SQL")
}

func TestSnapshotQueryOwnership(t *testing.T) {
	defs := []tabula.Definition{
		{Name: "notes", Statements: map[string]string{"list": "SELECT 1"}},
		{Name: "notes_view", Statements: map[string]string{"list.find": "SELECT 2", "list.extra": "SELECT 3"}, StatementQueries: map[string]string{"list.find": "list"}},
	}
	snapshot := RenderSnapshot(defs, "Review copy")
	require.Equal(t, snapshot, RenderSnapshot([]tabula.Definition{defs[1], defs[0]}, "Review copy"))
	got, err := ParseSnapshot(snapshot)
	require.NoError(t, err)
	require.Equal(t, defs, got)
	_, err = ParseSnapshot(snapshot + "\n-- notes_view\n-- another\nSELECT 4;\n")
	require.ErrorContains(t, err, "ambiguous query ownership")
	for _, header := range []string{
		"-- tabula:statement-queries {",
		"-- tabula:statement-queries {}",
		"-- tabula:statement-queries {\"Definition\":\"v\",\"Statements\":{\"a\":\"q\"}}\n-- tabula:statement-queries {\"Definition\":\"v\",\"Statements\":{\"b\":\"q\"}}",
	} {
		_, err := ParseSnapshot(header + "\n\n-- v\n-- a\nSELECT 1;\n")
		require.ErrorContains(t, err, "query header")
	}
}

func TestSnapshotKeepsCommentLinesInsideStatements(t *testing.T) {
	want := []tabula.Definition{
		{Name: "public.items", Statements: map[string]string{
			"inner":                    "SELECT id, code FROM public.items\n-- Sort items by their primary key.\nORDER BY id",
			"leading":                  "-- find one item\nSELECT id FROM public.items WHERE id = $1",
			"literal":                  "SELECT 'a;\n-- b' AS v",
			"stacked":                  "SELECT 1;\n-- trailing comment",
			"plain":                    "SELECT 2",
			"tabula:statement-lines 1": "SELECT 3",
			"unclosed":                 "SELECT '\n-- c",
		}},
		{Name: "public.notes", Statements: map[string]string{"get": "SELECT 1 -- note"}},
	}
	got, err := ParseSnapshot(RenderSnapshot(want, "Review copy"))
	require.NoError(t, err)
	require.Equal(t, want, got)

	earlier := "\n-- public.items\n-- get\nSELECT 1 -- note;\n-- list\nSELECT 2;\n"
	plain := []tabula.Definition{{Name: "public.items", Statements: map[string]string{"get": "SELECT 1 -- note", "list": "SELECT 2"}}}
	require.Equal(t, earlier, RenderSnapshot(plain))
	got, err = ParseSnapshot(earlier)
	require.NoError(t, err)
	require.Equal(t, plain, got)

	for _, truncated := range []string{
		"-- public.items\n-- get\n--tabula:statement-lines 3\nSELECT 1;\n",
		"-- public.items\n-- get\n--tabula:statement-lines 3\n-- one\nSELECT 1\n",
		"-- public.items\n-- get\n--tabula:statement-lines 3\n-- one\nSELECT 1\n\n-- public.notes\n-- get\nSELECT 2;\n",
	} {
		header := statementHeader("-- one\nSELECT 1\nUNION SELECT 2")
		_, err = ParseSnapshot(snapshotHeader + "\n" + strings.Replace(truncated, "--tabula:statement-lines 3", header, 1))
		require.ErrorContains(t, err, "invalid statement line count")
	}
}

func TestSnapshotCountedBodyIntegrity(t *testing.T) {
	raw := RenderSnapshot([]tabula.Definition{{Name: "items", Statements: map[string]string{"get": "-- one\nSELECT 1;\n-- end"}}})
	for _, damaged := range []string{
		strings.Replace(raw, "1;", "2;", 1),
		strings.Replace(raw, "-- end;\n", "", 1),
		strings.Replace(raw, "--tabula:statement-lines 3 ", "--tabula:statement-lines ", 1),
	} {
		require.NotEqual(t, raw, damaged)
		_, err := ParseSnapshot(damaged)
		require.Error(t, err)
	}
}
