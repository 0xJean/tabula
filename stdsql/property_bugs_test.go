package stdsql

import (
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/0xJean/tabula"
)

// Property test for counterexample C3: case-insensitive ManagedVars deduplication prevents ScopeVars/ContextVars overwrite.
func TestPropertyBug_C3_CaseInsensitiveManagedVars(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xc30001, 0xc30002))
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
	}
}

// Property test for statementLock & operationLease state-machine mutual exclusion and fail-closed poison.
func TestPropertyBug_919d42f_396fe6d_SessionLockStateMachine(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x919d42f, 0x396fe6d))
	for trial := range 200 {
		rootLock := new(statementLock)
		parent := &Session[struct{}]{mu: rootLock}

		// Open operation lease child.
		lease := &operationLease{parent: nil}
		child := &Session[struct{}]{mu: rootLock, operation: lease}
		rootLock.operation = lease

		// While child lease is active, parent must ALWAYS see ErrSessionBusy.
		require.ErrorIs(t, parent.tryLock(), tabula.ErrSessionBusy, "trial %d", trial)

		// Child can acquire and release lock cleanly when no cursor or failure exists.
		require.NoError(t, child.tryLock(), "trial %d", trial)
		// Overlapping lock while held returns ErrSessionBusy.
		require.ErrorIs(t, child.tryLock(), tabula.ErrSessionBusy, "trial %d", trial)
		rootLock.Unlock()

		// Simulate either unobserved write failure or random abandonment/close.
		switch rng.IntN(3) {
		case 0:
			rootLock.failOperation(tabula.ErrUnobservedWrite)
			require.ErrorIs(t, child.tryLock(), tabula.ErrUnobservedWrite, "trial %d", trial)
			require.ErrorIs(t, parent.tryLock(), tabula.ErrUnobservedWrite, "trial %d", trial)
			require.ErrorIs(t, rootLock.operationError(), tabula.ErrUnobservedWrite, "trial %d", trial)
		case 1:
			rootLock.Lock()
			rootLock.abandonOperations(nil)
			rootLock.Unlock()
			require.True(t, lease.closed.Load(), "trial %d", trial)
			require.ErrorIs(t, child.tryLock(), tabula.ErrSessionClosed, "trial %d", trial)
			require.ErrorIs(t, rootLock.operationError(), tabula.ErrSessionClosed, "trial %d", trial)
		case 2:
			rootLock.close()
			require.ErrorIs(t, parent.tryLock(), tabula.ErrSessionClosed, "trial %d", trial)
			require.ErrorIs(t, child.tryLock(), tabula.ErrSessionClosed, "trial %d", trial)
			require.True(t, errors.Is(parent.checkState(), tabula.ErrSessionClosed), "trial %d", trial)
		}
	}
}
