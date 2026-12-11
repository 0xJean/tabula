package pgxdriver

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestParseIdentifierFoldsOnlyASCII(t *testing.T) {
	for input, want := range map[string]pgx.Identifier{
		"ABC":            {"abc"},
		"Public.Items":   {"public", "items"},
		"Éitems.Ünits":   {"Éitems", "Ünits"},
		`"Éitems".LABEL`: {"Éitems", "label"},
		`public."Items"`: {"public", "Items"},
	} {
		got, err := parseIdentifier(input)
		require.NoError(t, err, input)
		require.Equal(t, want, got, input)
	}
}
