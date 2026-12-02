package tabula

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
)

type staticError string

func (e staticError) Error() string { return string(e) }

type notFoundError string

func (e notFoundError) Error() string { return string(e) }
func (notFoundError) Unwrap() error   { return sql.ErrNoRows }

type readOnlyPolicyError string

func (e readOnlyPolicyError) Error() string { return string(e) }
func (readOnlyPolicyError) Unwrap() error   { return ErrReadOnly }

const (
	ErrNotFound notFoundError = "tabula: no matching result row"

	ErrMultipleRows staticError = "tabula: more than one matching result row"

	ErrCallbackContext staticError = "context does not belong to this session callback"

	ErrCommit staticError = "transaction commit failed (outcome may be unknown)"

	ErrConflict           staticError = "row conflict or lost update"
	ErrOnce               staticError = "insert-only column changed on update"
	ErrNotDeleted         staticError = "soft delete needs the deleted column set"
	ErrRowCount           staticError = "write did not confirm exactly one row"
	ErrReadOnly           staticError = "operation requires a writable session and table"
	ErrScopeMismatch      staticError = "row scope differs from the bound session"
	ErrForbiddenStatement staticError = "statement attempts to modify session role or configuration"
	ErrForeignSession     staticError = "session was not issued for this registry"
	ErrNested             staticError = "nested transaction is not allowed"
	ErrSessionClosed      staticError = "session is closed"
	ErrCapabilityDenied   staticError = "operation denied by registry capability policy"

	ErrOperationDenied staticError = "operation denied by table write mode"

	ErrUnscopedRequiresReadOnly readOnlyPolicyError = "UnscopedReadOnly requires a read-only transaction"

	ErrSessionBusy staticError = "another operation is using the transaction"

	ErrUnique                staticError = "unique constraint violation"
	ErrForeignKey            staticError = "foreign key constraint violation"
	ErrCheck                 staticError = "check constraint violation"
	ErrNotNull               staticError = "not-null constraint violation"
	ErrSerialization         staticError = "serialization failure"
	ErrDeadlock              staticError = "deadlock detected"
	ErrRLSDenied             staticError = "row-level security policy denied the operation"
	ErrInsufficientPrivilege staticError = "insufficient PostgreSQL privilege"
	ErrCanceled              staticError = "statement canceled"
)

type ErrorClass string

const (
	ClassUnique                ErrorClass = "unique"
	ClassForeignKey            ErrorClass = "foreign_key"
	ClassCheck                 ErrorClass = "check"
	ClassNotNull               ErrorClass = "not_null"
	ClassSerialization         ErrorClass = "serialization"
	ClassDeadlock              ErrorClass = "deadlock"
	ClassCanceled              ErrorClass = "canceled"
	ClassRLSDenied             ErrorClass = "rls_denied"
	ClassInsufficientPrivilege ErrorClass = "insufficient_privilege"
	ClassOther                 ErrorClass = "other"
)

func SQLState(err error) string {
	_, state := sqlDiagnostic(err)
	return state
}

func ClassifyError(ctx context.Context, err error) (ErrorClass, error) {
	if err == nil {
		return "", nil
	}
	if (ctx != nil && ctx.Err() != nil) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		SQLState(err) == "57014" {
		return ClassCanceled, ErrCanceled
	}
	if diagnostic, ok := errors.AsType[traceDiagnostic](err); ok {
		return diagnostic.class, diagnostic.category
	}
	switch SQLState(err) {
	case "42501":
		if rlsViolation(err) {
			return ClassRLSDenied, ErrRLSDenied
		}
		return ClassInsufficientPrivilege, ErrInsufficientPrivilege
	case "23505":
		return ClassUnique, ErrUnique
	case "23503":
		return ClassForeignKey, ErrForeignKey
	case "23514":
		return ClassCheck, ErrCheck
	case "23502":
		return ClassNotNull, ErrNotNull
	case "40001":
		return ClassSerialization, ErrSerialization
	case "40P01":
		return ClassDeadlock, ErrDeadlock
	default:
		return ClassOther, nil
	}
}

func IsUniqueViolation(err error) bool { return SQLState(err) == "23505" }

func IsForeignKeyViolation(err error) bool { return SQLState(err) == "23503" }

func IsCheckViolation(err error) bool { return SQLState(err) == "23514" }

func IsNotNullViolation(err error) bool { return SQLState(err) == "23502" }

func IsSerializationFailure(err error) bool { return SQLState(err) == "40001" }

func IsDeadlock(err error) bool { return SQLState(err) == "40P01" }

func IsQueryCanceled(err error) bool { return SQLState(err) == "57014" }

func IsRejectedValue(err error) bool {
	switch SQLState(err) {
	case "22001", "22003", "23502", "23514", "22P02":
		return true
	}
	return false
}

func IsNumericOutOfRange(err error) bool { return SQLState(err) == "22003" }

func rlsViolation(err error) bool {
	pg, _ := sqlDiagnostic(err)
	if pg == nil {
		return false
	}
	v := reflect.ValueOf(pg)
	if v.Kind() == reflect.Pointer && !v.IsNil() {
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		r := v.FieldByName("Routine")
		if r.IsValid() && r.Kind() == reflect.String && r.String() != "" {
			return r.String() == "ExecWithCheckOptions" || r.String() == "check_enable_rls"
		}
	}
	msg := pg.Error()
	for _, prefix := range []string{"pq: ", "ERROR: "} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	return strings.HasPrefix(msg, "new row violates row-level security policy") || strings.HasPrefix(msg, "query would be affected by row-level security policy")
}

type stateCarrier = interface {
	error
	SQLState() string
}

func sqlDiagnostic(err error) (stateCarrier, string) {
	if nilError(err) {
		return nil, ""
	}
	pg, ok := errors.AsType[stateCarrier](err)
	if !ok || nilError(pg) {
		return nil, ""
	}
	state := pg.SQLState()
	if len(state) != 5 {
		return nil, ""
	}
	for i := range len(state) {
		c := state[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return nil, ""
		}
	}
	return pg, state
}

func nilError(err error) bool {
	v := reflect.ValueOf(err)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

func ConstraintName(err error) string {
	pg, _ := sqlDiagnostic(err)
	if pg == nil {
		return ""
	}
	if named, ok := pg.(interface{ ConstraintName() string }); ok {
		return named.ConstraintName()
	}
	v := reflect.Indirect(reflect.ValueOf(pg))
	if v.Kind() == reflect.Struct {
		for _, name := range [...]string{"Constraint", "ConstraintName"} {
			field, ok := v.Type().FieldByName(name)
			if ok && field.IsExported() && field.Type.Kind() == reflect.String {
				if value, err := v.FieldByIndexErr(field.Index); err == nil && value.String() != "" {
					return value.String()
				}
			}
		}
	}
	return ""
}
