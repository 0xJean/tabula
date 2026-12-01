package tabula

import (
	"strings"

	"github.com/0xJean/tabula/internal/pgstmt"
	"github.com/0xJean/tabula/internal/planrt"
)

const authCacheWriteRoutineMethod uint8 = 0xfe

// CheckAuthorized verifies the registry, receiving session and method before
// applying the policy to a registered call. Opt-in exceptions inspect the
// immutable compiled effects, never an application-editable AuthorizedSQL.
// Drivers also Open the call and enforce transaction, context and session guards.
func (g StatementGuard) CheckAuthorized(authority SQLAuthority, owner any, method CallMethod, call AuthorizedStatement) error {
	if err := authority.checkCall(owner, method, call); err != nil {
		return err
	}
	if !g.single {
		return nil
	}
	shape := call.shape
	if ShapeEffects(shape.Effects)&EffectWrite == 0 || method != CallExec && method != CallReturning && method != CallReturningEach {
		if ok, err := g.authCache.lookup(uint8(method), shape.SQL); ok {
			return err
		}
		return g.authCache.store(uint8(method), shape.SQL, g.Check(callPolicyMethod(method), shape.SQL))
	}
	// A signed graph can reveal additional native commands, notably the UPDATE
	// half of an upsert, that are not separate leading tokens in its SQL.
	if g.write != nil {
		for _, write := range shape.WriteEffects.Writes {
			if !g.write[strings.ToLower(write.Command)] {
				return statementDenial("registered write uses a disallowed command")
			}
		}
	}
	ok, err := g.authCache.lookup(uint8(method), shape.SQL)
	if !ok {
		err = g.authCache.store(uint8(method), shape.SQL, g.Check(callPolicyMethod(method), shape.SQL))
	}
	if err == nil {
		return nil
	}
	effects := shape.WriteEffects
	if effects.WriteCTE {
		return g.checkWriteCTE(shape)
	}
	if effects.WriteRoutine && g.allowWriteRoutine && signedWriteRoutines(shape) {
		if rOK, rErr := g.authCache.lookup(authCacheWriteRoutineMethod, shape.SQL); rOK {
			return rErr
		}
		return g.authCache.store(authCacheWriteRoutineMethod, shape.SQL, checkWriteRoutineSQL(shape.SQL))
	}
	return err
}

func checkWriteRoutineSQL(sql string) error {
	var buf [128]pgstmt.Token
	tokens, ok := pgstmt.SingleDMLInto(buf[:0], sql)
	if !ok {
		return singleStatementDenied
	}
	head := statementHeadIndex(tokens, 0, len(tokens))
	var bodiesBuf [4]tokenSpan
	mainStart, mainEnd, bodies := outerCommandSpan(tokens, head, len(tokens), bodiesBuf[:0])
	main := tokens[mainStart:mainEnd]
	if !isWord(main, "select") || len(bodies) != 0 || hasClause(main, "into") {
		return statementDenial("expected a registered write routine call")
	}
	return nil
}

func callPolicyMethod(method CallMethod) string {
	switch method {
	case CallExec:
		return "Exec"
	case CallScan:
		return "Scan"
	case CallEach:
		return "Each"
	case CallReturning, CallReturningEach:
		return "Returning"
	default:
		return ""
	}
}

func (g StatementGuard) checkWriteCTE(shape *planrt.CompiledShape) error {
	if !g.allowWriteCTE || !g.write["with"] || len(shape.WriteEffects.Writes) == 0 {
		return statementDenial("registered write CTEs are not enabled for this session")
	}
	if shape.WriteEffects.WriteRoutine && (!g.allowWriteRoutine || !signedWriteRoutines(shape)) {
		return statementDenial("registered write routines are not enabled for this session")
	}
	var buf [128]pgstmt.Token
	tokens, ok := pgstmt.SingleDMLInto(buf[:0], shape.SQL)
	if !ok {
		return singleStatementDenied
	}
	head := statementHeadIndex(tokens, 0, len(tokens))
	if !isWord(tokens[head:], "with") {
		return statementDenial("expected a registered WITH statement")
	}
	var pendingBuf [8]tokenSpan
	pending := append(pendingBuf[:0], tokenSpan{start: head, end: len(tokens)})
	for len(pending) > 0 {
		i := len(pending) - 1
		body := pending[i]
		pending = pending[:i]
		bodyHead := statementHeadIndex(tokens, body.start, body.end)
		var cmdStart, cmdEnd int
		cmdStart, cmdEnd, pending = outerCommandSpan(tokens, bodyHead, body.end, pending)
		cmd := tokens[cmdStart:cmdEnd]
		if len(cmd) == 0 {
			return statementDenial("unsupported common table expression")
		}
		if readCommand(cmd[0].Text) && !hasClause(cmd, "into") {
			continue
		}
		if !writeCommand(cmd[0].Text) || !g.write[cmd[0].Text] {
			return statementDenial("registered write CTE uses a disallowed command")
		}
	}
	return nil
}

func signedWriteRoutines(shape *planrt.CompiledShape) bool {
	found := false
	for _, routine := range shape.Routines {
		if routine.ReadOnly {
			continue
		}
		found = true
		granted := false
		for _, grant := range shape.FunctionGrants {
			if grant.Function == routine.Signature && grant.Privilege == "EXECUTE" {
				granted = true
				break
			}
		}
		if !granted {
			return false
		}
	}
	return found
}
