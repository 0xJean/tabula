package pgxdriver

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

// Property test for counterexample C3 and pgx bind-arg guard via pgxdriver.NewRunner.
func TestPropertyBug_C3_PolicyAndBindArgs(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xc30010, 0x396fe6d))
	flipCase := func(s string) string {
		b := []byte(s)
		changed := false
		for i, c := range b {
			if c >= 'a' && c <= 'z' && rng.IntN(2) == 1 {
				b[i] = c - ('a' - 'A')
				changed = true
			}
		}
		if !changed {
			b[0] = strings.ToUpper(s[:1])[0]
		}
		return string(b)
	}
	dummyPool := new(pgxpool.Pool)
	for trial := range 100 {
		base := "demo.scope_" + string(rune('a'+rng.IntN(26)))
		variant := flipCase(base)
		_, err := NewRunner(dummyPool, ScopePolicy[string]{
			ManagedVars: []string{base, variant},
		}, RunnerOptions{})
		require.Error(t, err, "trial %d: case-colliding ManagedVars (%q, %q) must be rejected", trial, base, variant)
	}
	require.ErrorIs(t, authorizedBindArgs([]any{1, pgx.QueryExecModeSimpleProtocol}), tabula.ErrStatementAuthority)
	require.NoError(t, authorizedBindArgs([]any{1, "safe", int64(42)}))
}
