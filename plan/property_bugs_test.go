package plan

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

// Property test for commit 0ec19a1: slice bindings snapshot caller input so
// post-bind mutation never corrupts paired list/count statements.
func TestPropertyBug_0ec19a1_BindingSliceSnapshotIsolation(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x0ec19a1, 0xabcdef))
	ids := Input("ids", ArrayOf(Int8()))
	tags := Input("tags", ArrayOf(Text()))

	for trial := range 200 {
		n := 1 + rng.IntN(8)
		inIDs := make([]int64, n)
		inTags := make([]string, n)
		for i := range n {
			inIDs[i] = rng.Int64N(10000)
			inTags[i] = string(rune('a'+rng.IntN(26))) + "_tag"
		}
		origIDs := slices.Clone(inIDs)
		origTags := slices.Clone(inTags)

		bIDs := BindValue(ids, inIDs)
		bTags := BindValue(tags, inTags)
		require.NoError(t, bIDs.err, "trial %d", trial)
		require.NoError(t, bTags.err, "trial %d", trial)

		// Mutate caller slices aggressively after binding.
		for i := range n {
			inIDs[i] = -999
			inTags[i] = "CORRUPTED"
		}
		require.Equal(t, origIDs, bIDs.value, "trial %d: int64 slice binding must be isolated from caller mutation", trial)
		require.Equal(t, origTags, bTags.value, "trial %d: string slice binding must be isolated from caller mutation", trial)
	}
}

// Property test for counterexample C9: readOrderDeterminesValue rejects all
// PostgreSQL types where equality can identify observably distinct values.
func TestPropertyBug_C9_OrderDeterminesValue(t *testing.T) {
	goType := reflect.TypeFor[string]()
	nonCanonical := []string{"numeric", "float4", "float8", "interval", "bpchar", "jsonb", "citext", "timetz"}
	for _, name := range nonCanonical {
		ct := catalogType{Schema: "pg_catalog", Name: name, GoType: goType}
		require.False(t, readOrderDeterminesValue(ct), "scalar %s must not be marked exact", name)
		arr := catalogType{Schema: "pg_catalog", Name: name, GoType: goType, Element: &ct}
		require.False(t, readOrderDeterminesValue(arr), "array %s[] must not be marked exact", name)
	}

	canonical := []string{"int2", "int4", "int8", "bool", "uuid", "timestamptz", "bytea", "text"}
	for _, name := range canonical {
		ct := catalogType{Schema: "pg_catalog", Name: name, GoType: goType}
		require.True(t, readOrderDeterminesValue(ct), "scalar %s should be exact", name)
		arr := catalogType{Schema: "pg_catalog", Name: name, GoType: goType, Element: &ct}
		require.True(t, readOrderDeterminesValue(arr), "array %s[] should be exact", name)
	}

	// Non-comparable types also return false.
	require.False(t, readOrderDeterminesValue(catalogType{Schema: "pg_catalog", Name: "json", GoType: goType}))
	_ = tabula.ErrLegacySQL
}
