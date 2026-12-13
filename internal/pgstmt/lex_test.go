package pgstmt

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLexEscapeStrings(t *testing.T) {
	for _, tc := range []struct{ sql, value string }{
		{`E'\''`, `\'`},
		{`e'\''`, `\'`},
		{`E'\\'`, `\\`},
		{`E'a''b'`, "a'b"},
		{`E'don\'t; SET ROLE postgres'`, `don\'t; SET ROLE postgres`},
	} {
		require.Equal(t, []Token{{Literal, tc.value}, {Symbol, ";"}, {Word, "reset"}, {Word, "all"}},
			Lex(tc.sql+"; RESET ALL"), tc.sql)
	}
	require.Equal(t, []Token{{Literal, `unclosed\`}}, Lex(`E'unclosed\`))
	require.Equal(t, []Token{{Word, "name"}, {Symbol, ","}, {Literal, "SET ROLE x"}}, Lex(`name, 'SET ROLE x'`))
}

func TestLexUnicodeIdentifierPrefix(t *testing.T) {
	require.Equal(t, []Token{{Symbol, "u&"}, {Quoted, "label"}}, Lex(`U&"label"`))
	for _, expr := range []string{`u & "mask"`, `u/* comment */&"mask"`, `u& "mask"`} {
		require.Equal(t, []Token{{Word, "u"}, {Symbol, "&"}, {Quoted, "mask"}}, Lex(expr), expr)
	}
}

func TestDataStatementBoundaries(t *testing.T) {
	for _, q := range []string{`SELECT $1, $$one; two$$;`, `(SELECT 'a''b')`, `/* outer /* inner */ */ UPDATE "MiXeD" SET x=1`} {
		_, ok := DML(q)
		require.True(t, ok, q)
	}
	for _, q := range []string{"", "(", "RESET ALL", "SELECT 1; SELECT 2"} {
		_, ok := DML(q)
		require.False(t, ok, q)
	}
	tokens := Lex(`SELECT "With.Dot", Äbc, $tag$note;$tag$ FROM items`)
	require.Contains(t, tokens, Token{Quoted, "With.Dot"})
	require.Contains(t, tokens, Token{Word, "Äbc"})
	require.Contains(t, tokens, Token{Literal, "note;"})
}

func TestLexNumericLiteralsAndEscapeContinuation(t *testing.T) {
	require.Equal(t, []Token{{Word, "select"}, {Number, "1."}, {Word, "into"}, {Word, "zz"}}, Lex(`SELECT 1. INTO zz`))
	require.Equal(t, []Token{{Word, "select"}, {Number, "0."}, {Word, "for"}, {Word, "update"}}, Lex(`SELECT 0. FOR UPDATE`))
	require.Equal(t, []Token{{Number, "1"}, {Symbol, "."}, {Symbol, "."}, {Number, "5"}}, Lex(`1..5`))
	require.Equal(t, []Token{{Number, ".5"}, {Symbol, ","}, {Number, "1e5"}, {Symbol, ","}, {Number, "1.e+5"}, {Symbol, ","}, {Number, "1_000."}, {Symbol, ","}, {Number, "0x1f"}, {Symbol, ","}, {Number, "0o77"}, {Symbol, ","}, {Number, "0b10"}},
		Lex(`.5, 1e5, 1.e+5, 1_000., 0x1f, 0o77, 0b10`))
	require.Equal(t, []Token{{Number, "1."}, {Word, "end"}}, Lex(`1.end`))

	toks, ok := LexInto(nil, "SELECT E'a'\n'\\'; SELECT '; SET ROLE admin; --'", true)
	require.True(t, ok)
	require.Contains(t, toks, Token{Word, "set"})
	require.Contains(t, toks, Token{Word, "role"})
	require.Contains(t, toks, Token{Word, "admin"})

	_, ok = LexInto(nil, `SELECT 'foo\'bar'`, true)
	require.False(t, ok)
}
