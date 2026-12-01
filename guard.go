package tabula

import (
	"github.com/0xJean/tabula/internal/pgstmt"
)

type readOnlyGuardError struct{ err error }

func (e readOnlyGuardError) Error() string { return "read-only transaction: " + e.err.Error() }
func (e readOnlyGuardError) Unwrap() []error {
	return []error{ErrReadOnly, e.err}
}

var checkSessionEscape = compileSessionGuard(SessionGuardConfig{
	ForbidRole:                 true,
	ForbidSessionAuthorization: true,
	ForbidSetConfig:            true,
}, false)

var checkReadOnlyTransaction = compileSessionGuard(SessionGuardConfig{}, true)

// GuardNoSessionEscape rejects role and session-authorization changes, RESET ALL,
// DISCARD ALL, transaction-ending commands (COMMIT, END, ABORT, non-savepoint
// ROLLBACK, PREPARE TRANSACTION), updates to pg_settings, and calls to
// set_config. It checks each statement and rejects anonymous DO blocks and
// Unicode-escaped identifiers.
// Ordinary quoted identifiers, literals and comments follow PostgreSQL token
// boundaries.
//
// Pass it directly to stdsql.ScopePolicy.GuardQuery or
// pgxdriver.ScopePolicy.GuardQuery.
func GuardNoSessionEscape(query string) error {
	var buf [128]pgstmt.Token
	toks, _ := pgstmt.LexInto(buf[:0], query, false)
	return checkSessionEscape.check(toks)
}

// GuardReadOnly admits a single SELECT or WITH statement and applies
// GuardNoSessionEscape. Adapters must also use a read-only PostgreSQL
// connection to enforce write restrictions inside CTEs and functions.
func GuardReadOnly(query string) error {
	var buf [128]pgstmt.Token
	tokens, ok := pgstmt.SingleDMLInto(buf[:0], query)
	if !ok || (tokens[0].Text != "select" && tokens[0].Text != "with") {
		return ErrReadOnly
	}
	return checkSessionEscape.check(tokens)
}

// GuardReadOnlyTransaction keeps transaction control with the runner. It
// returns an error matching both ErrReadOnly and ErrForbiddenStatement for
// transaction-ending commands, SET TRANSACTION, updates to pg_settings, and
// changes to transaction_read_only or default_transaction_read_only. Calls to set_config
// require a literal unprotected key. Savepoints remain available. Use it with
// an established PostgreSQL READ ONLY transaction to enforce access inside
// functions and other indirect SQL.
func GuardReadOnlyTransaction(query string) error {
	var buf [128]pgstmt.Token
	toks, _ := pgstmt.LexInto(buf[:0], query, false)
	if err := checkReadOnlyTransaction.check(toks); err != nil {
		return readOnlyGuardError{err: err}
	}
	return nil
}
