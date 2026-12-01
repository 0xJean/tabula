package postgresfixture

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Property test for commits c6881f3, 32f3fef, and 194d59d:
// pruneCandidate eligibility honors maxIdle strictly, rejects missing/malformed
// last-use marks, and stageName maps templates injectively.
func TestPropertyBug_c6881f3_32f3fef_194d59d_PruneEligibility(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xc6881f3, 0x32f3fef))
	baseNow := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	for trial := range 200 {
		digest := fmt.Sprintf("%048x", rng.Uint64())
		tpl := templatePrefix + digest
		stg := stageName(tpl)
		require.Equal(t, stagePrefix+digest, stg, "trial %d", trial)

		maxIdle := time.Duration(1+rng.IntN(3600)) * time.Second
		// Staging databases are always eligible once their publication lock is free.
		require.True(t, (pruneCandidate{name: stg, comment: "", now: baseNow}).eligible(maxIdle), "trial %d", trial)

		// Templates with missing or malformed comments are NEVER pruned.
		require.False(t, (pruneCandidate{name: tpl, comment: "", now: baseNow}).eligible(maxIdle), "trial %d", trial)
		require.False(t, (pruneCandidate{name: tpl, comment: "foreign description", now: baseNow}).eligible(maxIdle), "trial %d", trial)
		require.False(t, (pruneCandidate{name: tpl, comment: usedMark + "not-a-timestamp", now: baseNow}).eligible(maxIdle), "trial %d", trial)

		// Strict idle boundary: age > maxIdle => eligible; age <= maxIdle => protected.
		age := time.Duration(rng.IntN(7200)) * time.Second
		lastUsed := baseNow.Add(-age)
		comment := usedMark + lastUsed.UTC().Format(time.RFC3339Nano)
		c := pruneCandidate{name: tpl, comment: comment, now: baseNow}
		require.Equal(t, age > maxIdle, c.eligible(maxIdle), "trial %d: age=%v maxIdle=%v", trial, age, maxIdle)
	}
}
