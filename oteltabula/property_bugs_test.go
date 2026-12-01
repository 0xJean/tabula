package oteltabula

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

// Property test for commits bcadcab and b3f4c44: metric attributes NEVER emit
// unbounded per-tenant scope or statement key labels, while trace spans retain them.
func TestPropertyBug_bcadcab_BoundedMetricCardinality(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xbcadcab, 0xb3f4c44))
	classes := []tabula.ErrorClass{"", tabula.ClassUnique, tabula.ClassRLSDenied, tabula.ClassInsufficientPrivilege, tabula.ClassCanceled}

	for trial := range 200 {
		info := tabula.TraceInfo{
			Key:    fmt.Sprintf("tabula.inline.%012x", rng.Uint64()),
			Table:  fmt.Sprintf("public.items_%d", rng.IntN(5)),
			Action: []string{"select", "insert", "update", "delete"}[rng.IntN(4)],
			Scope:  fmt.Sprintf("scope_%d", rng.IntN(1_000_000)),
			Role:   "scope_reader",
		}
		cls := classes[rng.IntN(len(classes))]
		mAttrs := metricAttrs(info, cls, nil)
		for _, kv := range mAttrs {
			require.NotEqual(t, "tabula.scope", string(kv.Key), "trial %d: metric leaked high-cardinality scope", trial)
			require.NotEqual(t, "tabula.key", string(kv.Key), "trial %d: metric leaked high-cardinality key", trial)
		}
		sAttrs := spanAttrs(info, nil)
		var sawScope, sawKey bool
		for _, kv := range sAttrs {
			if kv.Key == "tabula.scope" {
				sawScope = true
			}
			if kv.Key == "tabula.key" {
				sawKey = true
			}
		}
		require.True(t, sawScope && sawKey, "trial %d: trace span must keep scope and key", trial)
	}
}
