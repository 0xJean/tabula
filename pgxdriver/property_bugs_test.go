package pgxdriver

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

// Property test for counterexample C3 and lock state machine on pgxdriver.
func TestPropertyBug_C3_919d42f_396fe6d_PolicyAndLockStateMachine(t *testing.T) {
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
	for trial := range 100 {
		base := "demo.scope_" + string(rune('a'+rng.IntN(26)))
		variant := flipCase(base)
		_, err := compilePolicy(ScopePolicy[string]{
			ManagedVars: []string{base, variant},
		}, RunnerOptions{})
		require.Error(t, err, "trial %d: case-colliding ManagedVars (%q, %q) must be rejected", trial, base, variant)

		rootLock := new(statementLock)
		parent := &Session[struct{}]{mu: rootLock}
		lease := &operationLease{parent: nil}
		child := &Session[struct{}]{mu: rootLock, operation: lease}
		rootLock.operation = lease
		require.ErrorIs(t, parent.tryLock(), tabula.ErrSessionBusy, "trial %d", trial)
		require.NoError(t, child.tryLock(), "trial %d", trial)
		rootLock.Unlock()
		rootLock.failOperation(tabula.ErrUnobservedWrite)
		require.ErrorIs(t, parent.tryLock(), tabula.ErrUnobservedWrite, "trial %d", trial)
	}
}
