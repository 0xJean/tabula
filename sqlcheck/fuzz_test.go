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
	f.Add("-- tabula:statement-terminators lexical\n\n-- public.items\n-- list\n-- lead\nSELECT 'a;\n-- b' FROM public.items\n-- sort by key\nORDER BY id\n-- tail\n;\n-- get\nSELECT 1;\n")
	f.Add("\n-- b\n-- k\nSELECT 1;\n\n-- a\n-- k\nSELECT '\n--;\n")
	f.Add("-- tabula:statement-terminators lexical\n\n--\n--\n")
	f.Add("-- tabula:statement-terminators lexical\n\n-- b\n-- k\nSELECT 1;\n\n-- a\n-- k\nSELECT '\n-- c\n")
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
