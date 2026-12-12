package sqlcheck

import (
	"testing"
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
	f.Fuzz(func(t *testing.T, raw string) {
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
	})
}
