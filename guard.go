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

func GuardNoSessionEscape(query string) error {
	var buf [128]pgstmt.Token
	toks, _ := pgstmt.LexInto(buf[:0], query, false)
	return checkSessionEscape.check(toks)
}

func GuardReadOnly(query string) error {
	var buf [128]pgstmt.Token
	tokens, ok := pgstmt.SingleDMLInto(buf[:0], query)
	if !ok || (tokens[0].Text != "select" && tokens[0].Text != "with") {
		return ErrReadOnly
	}
	return checkSessionEscape.check(tokens)
}

func GuardReadOnlyTransaction(query string) error {
	var buf [128]pgstmt.Token
	toks, _ := pgstmt.LexInto(buf[:0], query, false)
	if err := checkReadOnlyTransaction.check(toks); err != nil {
		return readOnlyGuardError{err: err}
	}
	return nil
}
