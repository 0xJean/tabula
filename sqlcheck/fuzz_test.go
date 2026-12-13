package sqlcheck

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/0xJean/tabula"
)

func FuzzParseSnapshot(f *testing.F) {
	f.Add("-- header\n\n-- public.items\n-- get\nSELECT id FROM public.items WHERE id = $1;\n")
	f.Add("\n-- public.a\n-- insert\nINSERT INTO public.a (id)\nVALUES ($1);\n")
	f.Add("")
	f.Add("-- only comment")
	f.Add("-- tabula:statement-queries {\"Definition\":\"v\",\"Statements\":{\"list.find\":\"list\"}}\n\n-- v\n-- list.find\nSELECT 1;\n")
	f.Add("SELECT 1;")
	f.Add("-- t\n-- k\n;\n")
	f.Add("-- public.items\n-- blank\nSELECT id\n\nFROM public.items\nWHERE note <> 'a\n\nb';\n")
	f.Add("-- public.items\n-- one\n--tabula:statement-lines 2\nSELECT 1;\n-- trailing comment;\n-- two\nSELECT 2;\n\n-- public.notes\n-- get\n--tabula:statement-lines 3\n-- lead\n\nSELECT '\n")
	f.Add("\n-- b\n-- k\nSELECT 1;\n\n-- a\n-- k\nSELECT '\n--;\n")
	f.Add("-- t\n-- k\n--tabula:statement-lines 1\n--tabula:statement-lines 9\n")
	f.Add("-- d\n-- k\n--tabula:statement-lines 9223372036854775807\nSELECT 1;\n")
	f.Add("-- public.items\n-- get\n--tabula:statement-lines 3\n-- one\nSELECT 1\n")
	f.Add("--\n-- 0\n0\r\r\n0")
	f.Add("-- second\nSELECT 1\r\r\nUNION SELECT 2")
	f.Add(snapshotHeader + "\n-- items\n-- get\n-- lead\nSELECT 1;\n")
	f.Add(RenderSnapshot([]tabula.Definition{{Name: "items", Statements: map[string]string{"get": "-- lead\nSELECT 1", "next": "SELECT 2"}}}))
	f.Fuzz(func(t *testing.T, raw string) {
		if query := strings.TrimSpace(raw); query != "" {
			input := map[string]string{"get": query, "next": "SELECT 42"}
			want := map[string]string{"get": strings.ReplaceAll(query, "\r\n", "\n"), "next": "SELECT 42"}
			got, err := ParseSnapshot(RenderSnapshot([]tabula.Definition{{Name: "items", Statements: input}}))
			if err != nil || len(got) != 1 || got[0].Name != "items" || !maps.Equal(want, got[0].Statements) {
				t.Fatalf("generated query changed: %q, %v", query, err)
			}
		}
		defs, err := ParseSnapshot(raw)
		if err != nil || len(defs) == 0 {
			return
		}
		rendered := RenderSnapshot(defs)
		reparsed, err := ParseSnapshot(rendered)
		if err != nil {
			t.Fatalf("round-trip ParseSnapshot failed: %v\nrendered:\n%s", err, rendered)
		}
		if len(reparsed) != len(defs) {
			t.Fatalf("round-trip table count mismatch: %d vs %d", len(reparsed), len(defs))
		}
		slices.SortFunc(defs, func(left, right tabula.Definition) int { return strings.Compare(left.Name, right.Name) })
		for index, def := range defs {
			if def.Name != reparsed[index].Name || !maps.EqualFunc(def.Statements, reparsed[index].Statements, func(want, got string) bool {
				return strings.ReplaceAll(want, "\r\n", "\n") == got
			}) {
				t.Fatalf("round-trip statement mismatch: %q vs %q", def.Statements, reparsed[index].Statements)
			}
		}
	})
}
