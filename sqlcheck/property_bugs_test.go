package sqlcheck

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

func TestPropertyBug_14afdb6_a70a7f2_C8_InferAccess(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x14afdb6, 0xc8c8c8))
	multiWordCasts := []string{
		"double precision",
		"character varying",
		"char varying",
		"bit varying",
		"timestamp with time zone",
		"timestamp without time zone",
		"time with time zone",
		"time without time zone",
	}
	lockClauses := []string{"FOR UPDATE", "FOR SHARE", "FOR NO KEY UPDATE", "FOR KEY SHARE"}

	for trial := range 200 {
		tbl := fmt.Sprintf("public.items_%d", trial%7)
		quotedTbl := fmt.Sprintf(`"public"."items_%d"`, trial%7)

		notKw := ""
		if rng.IntN(2) == 1 {
			notKw = "NOT "
		}
		cast := multiWordCasts[rng.IntN(len(multiWordCasts))]
		updNoRead := fmt.Sprintf(
			"UPDATE %s SET a = $1::%s, b = extract(epoch FROM $2::timestamp with time zone), c = trim(both ' ' FROM $3) WHERE $4 IS %sDISTINCT FROM $5",
			tbl, cast, notKw,
		)
		got, err := inferAccess(updNoRead)
		require.NoError(t, err, "trial %d: %s", trial, updNoRead)
		require.Equal(t, []PolicyAccess{{Table: quotedTbl, Command: "UPDATE"}}, got, "trial %d: %s", trial, updNoRead)

		insPlain := fmt.Sprintf("INSERT INTO %s (id, conflict, update) VALUES ($1, $2, $3)", tbl)
		got, err = inferAccess(insPlain)
		require.NoError(t, err, "trial %d", trial)
		require.Equal(t, []PolicyAccess{{Table: quotedTbl, Command: "INSERT"}}, got, "trial %d", trial)

		insDoNothing := fmt.Sprintf("INSERT INTO %s (id, update) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING", tbl)
		got, err = inferAccess(insDoNothing)
		require.NoError(t, err, "trial %d", trial)
		require.Equal(t, []PolicyAccess{{Table: quotedTbl, Command: "INSERT"}, {Table: quotedTbl, Command: "SELECT"}}, got, "trial %d", trial)

		insUpsert := fmt.Sprintf("INSERT INTO %s (id, name) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name", tbl)
		got, err = inferAccess(insUpsert)
		require.NoError(t, err, "trial %d", trial)
		require.Contains(t, got, PolicyAccess{Table: quotedTbl, Command: "INSERT"})
		require.Contains(t, got, PolicyAccess{Table: quotedTbl, Command: "SELECT"})
		require.Contains(t, got, PolicyAccess{Table: quotedTbl, Command: "UPDATE"})

		selSubstr := fmt.Sprintf("SELECT substring(name FROM 1 FOR %d) FROM %s", 1+rng.IntN(5), tbl)
		got, err = inferAccess(selSubstr)
		require.NoError(t, err, "trial %d", trial)
		require.Equal(t, []PolicyAccess{{Table: quotedTbl, Command: "SELECT"}}, got, "trial %d", trial)

		selLock := fmt.Sprintf("SELECT id FROM %s WHERE id = $1 %s", tbl, lockClauses[rng.IntN(len(lockClauses))])
		got, err = inferAccess(selLock)
		require.NoError(t, err, "trial %d", trial)
		require.Equal(t, []PolicyAccess{{Table: quotedTbl, Command: "SELECT"}, {Table: quotedTbl, Command: "UPDATE"}}, got, "trial %d", trial)
	}
}

func TestPropertyBug_e554dae_RoleBindingDescriptorIsolation(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xe554dae, 0xd8bba34))
	for trial := range 50 {
		nDefs := 2 + rng.IntN(4)
		defs := make([]tabula.Definition, nDefs)
		for i := range nDefs {
			name := fmt.Sprintf("public.rel_%d", i)
			defs[i] = tabula.Definition{
				Name: name,
				Statements: map[string]string{
					"get":        fmt.Sprintf("SELECT id FROM %s WHERE id = $1", name),
					"list.page":  fmt.Sprintf("SELECT id FROM %s ORDER BY id LIMIT $1 OFFSET $2", name),
					"list.count": fmt.Sprintf("SELECT count(*) FROM %s", name),
				},
				StatementQueries: map[string]string{
					"list.page":  "list",
					"list.count": "list",
				},
			}
		}
		target := rng.IntN(nDefs)
		targetName := defs[target].Name
		inv := SQLInventory{
			Sites: []SQLSite{{
				ID:         "site_list",
				Kind:       "composed_query",
				Definition: targetName,
				QueryKey:   "list",
				SQL:        defs[target].Statements["list.page"],
			}},
		}
		roleWork, err := inv.BindRolesWithDefinitions(map[string]SQLBinding{
			"site_list": {
				Roles: []string{"scope_reader"},
			},
		}, defs, nil)
		require.NoError(t, err, "trial %d", trial)
		stmts := roleWork["scope_reader"]
		require.Len(t, stmts, 2, "trial %d: expected exact page+count variants", trial)
		for _, s := range stmts {
			require.True(t, slices.Contains([]string{
				defs[target].Statements["list.page"],
				defs[target].Statements["list.count"],
			}, s.SQL), "trial %d: leaked foreign descriptor SQL %q", trial, s.SQL)
		}
	}
}
