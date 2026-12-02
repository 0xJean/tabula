package tabula

import (
	"context"
	"slices"

	"github.com/0xJean/tabula/internal/planrt"
)

type SQLAuthority struct{ issuer *planrt.Issuer }

func (r *Registry[S]) SQLAuthority() SQLAuthority { return SQLAuthority{r.statementIssuer} }

func (a SQLAuthority) IsZero() bool { return a.issuer == nil }

func (a SQLAuthority) DeniesLegacySQL() bool { return a.issuer != nil && a.issuer.Strict }

const ErrStatementAuthority staticError = "tabula: statement authority or session does not match"

type CallMethod uint8

const (
	CallExec CallMethod = iota + 1
	CallScan
	CallEach
	CallReturning
	CallReturningEach
)

type AuthorizedStatement struct {
	method           CallMethod
	shape            *planrt.CompiledShape
	owner            any
	args             []any
	secret           []bool
	quiet, allSecret bool
	verifiedOwner    bool
}

func (c AuthorizedStatement) Method() CallMethod { return c.method }

type AuthorizedSQL struct {
	Query, Key       string
	Args             []any
	Effects          ShapeEffects
	SecretArgs       []bool
	table, action    string
	quiet, allSecret bool
}

func (q AuthorizedSQL) ObservationContext(ctx context.Context) context.Context {
	meta, _ := StatementMetaFrom(ctx)
	meta.Key, meta.Table, meta.Action = q.Key, q.table, q.action
	meta.Quiet, meta.AllSecret = q.quiet, q.allSecret || meta.AllSecret
	meta.SecretArgs = q.SecretArgs
	return WithStatementMeta(ctx, meta)
}

func (a SQLAuthority) Open(owner any, method CallMethod, call AuthorizedStatement) (AuthorizedSQL, error) {
	if err := a.checkCall(owner, method, call); err != nil {
		return AuthorizedSQL{}, err
	}
	s := call.shape
	return AuthorizedSQL{
		Query: s.SQL, Key: s.ObservationKey, Args: slices.Clone(call.args), Effects: ShapeEffects(s.Effects),
		SecretArgs: slices.Clone(call.secret), table: s.TableName, action: s.Action, quiet: call.quiet, allSecret: call.allSecret,
	}, nil
}

func (a SQLAuthority) checkCall(owner any, method CallMethod, call AuthorizedStatement) error {
	if a.IsZero() || method != call.method || call.shape == nil || call.shape.Authority != a.issuer {
		return ErrStatementAuthority
	}
	if call.verifiedOwner {
		if call.owner != owner {
			return ErrStatementAuthority
		}
		return nil
	}
	if !eligibleOwner(owner) || call.owner != owner {
		return ErrStatementAuthority
	}
	return nil
}

type AuthorizedSession interface {
	ExecAuthorized(context.Context, AuthorizedStatement) (int64, error)
	ScanAuthorized(context.Context, AuthorizedStatement, ...any) error
	EachAuthorized(context.Context, AuthorizedStatement, func(func(...any) error) error) error
}
