package pqdriver

import (
	"database/sql"
	"database/sql/driver"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

// Property test for commit d8bba34: nullable array round-trip preserves SQL NULL
// elements, empty arrays, nil arrays, and special string characters identically.
func TestPropertyBug_d8bba34_NullableArrayRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xd8bba34, 0x1234567))

	strWrap, err := ArrayColumn(reflect.TypeFor[[]*string]())
	require.NoError(t, err)
	intWrap, err := ArrayColumn(reflect.TypeFor[[]*int64]())
	require.NoError(t, err)

	tricky := []string{"", "NULL", "null", `"quoted"`, `back\slash`, "a,b", "{brace}", "normal"}
	for trial := range 200 {
		var in []*string
		switch rng.IntN(5) {
		case 0:
			in = nil
		case 1:
			in = []*string{}
		default:
			n := 1 + rng.IntN(8)
			in = make([]*string, n)
			for i := range n {
				if rng.IntN(3) == 0 {
					continue
				}
				s := tricky[rng.IntN(len(tricky))]
				in[i] = &s
			}
		}
		val, err := strWrap(&in).(driver.Valuer).Value()
		require.NoError(t, err, "trial %d", trial)

		var out []*string
		require.NoError(t, strWrap(&out).(sql.Scanner).Scan(val), "trial %d", trial)
		if in == nil {
			require.Nil(t, out, "trial %d: nil slice must remain nil", trial)
		} else {
			require.NotNil(t, out, "trial %d: non-nil slice must remain non-nil", trial)
			require.Equal(t, len(in), len(out), "trial %d", trial)
			for i := range in {
				if in[i] == nil {
					require.Nil(t, out[i], "trial %d elem %d", trial, i)
				} else {
					require.NotNil(t, out[i], "trial %d elem %d", trial, i)
					require.Equal(t, *in[i], *out[i], "trial %d elem %d", trial, i)
				}
			}
		}

		// Int64 nullable array round-trip.
		n := rng.IntN(6)
		intIn := make([]*int64, n)
		for i := range n {
			if rng.IntN(3) == 0 {
				continue
			}
			v := rng.Int64N(2000) - 1000
			intIn[i] = &v
		}
		iv, err := intWrap(&intIn).(driver.Valuer).Value()
		require.NoError(t, err, "trial %d", trial)
		var intOut []*int64
		require.NoError(t, intWrap(&intOut).(sql.Scanner).Scan(iv), "trial %d", trial)
		require.Equal(t, intIn, intOut, "trial %d", trial)
	}
}
