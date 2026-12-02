package tabula

import (
	"context"
	"errors"
	"reflect"
)

type sessionToken struct{ _ byte }

type SessionKey struct {
	token *sessionToken
}

type SessionProof struct {
	token *sessionToken
	owner any
}

func NewSessionKey() SessionKey {
	return SessionKey{token: new(sessionToken)}
}

func (k SessionKey) IsZero() bool { return k.token == nil }

func (k SessionKey) Sign(owner any) SessionProof {
	if k.token == nil || !eligibleOwner(owner) {
		return SessionProof{}
	}
	return SessionProof{token: k.token, owner: owner}
}

func eligibleOwner(owner any) bool {
	if owner == nil {
		return false
	}
	v := reflect.ValueOf(owner)
	return v.Kind() == reflect.Pointer && !v.IsNil() && v.Type().Elem().Size() > 0
}

func (r *Registry[S]) Seal(key SessionKey) error {
	if r == nil || !r.requireSealed || key.token == nil || !r.sessionToken.CompareAndSwap(nil, key.token) {
		prefix := "tabula"
		if r != nil && r.prefix != "" {
			prefix = r.prefix
		}
		return errors.New(prefix + ".Seal: registry cannot accept this session key")
	}
	return nil
}

func (r *Registry[S]) checkSession(s Session[S]) error {
	if r == nil {
		return nil
	}
	tok := r.sessionToken.Load()
	if tok == nil && !r.requireSealed {
		return r.checkSQLAuthority(s)
	}
	if tok == nil || !eligibleOwner(s) {
		return ErrForeignSession
	}
	holder, ok := s.(interface{ SessionProof() SessionProof })
	if !ok {
		return ErrForeignSession
	}
	proof := holder.SessionProof()
	if proof.token != tok || proof.owner != any(s) {
		return ErrForeignSession
	}
	return r.checkSQLAuthority(s)
}

func (r *Registry[S]) checkSQLAuthority(s Session[S]) error {
	want := r.SQLAuthority()
	var got SQLAuthority
	if provider, ok := s.(interface{ SQLAuthority() SQLAuthority }); ok {
		if !eligibleOwner(s) {
			return ErrStatementAuthority
		}
		got = provider.SQLAuthority()
	}
	if want.DeniesLegacySQL() || got.DeniesLegacySQL() {
		if _, ok := s.(AuthorizedSession); !ok || got != want {
			return ErrStatementAuthority
		}
	}
	return nil
}

type txContextKey struct{}

type txMarker struct{ callback *byte }

func BindCallbackContext(ctx context.Context) (context.Context, func(context.Context) error) {
	if ctx == nil {
		ctx = context.Background()
	}
	marker := txMarker{callback: new(byte)}
	return context.WithValue(ctx, txContextKey{}, marker), func(candidate context.Context) error {
		if candidate == nil || candidate.Value(txContextKey{}) != marker {
			return ErrCallbackContext
		}
		return nil
	}
}

func MarkTransaction(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if InTransaction(ctx) {
		return ctx
	}
	return context.WithValue(ctx, txContextKey{}, txMarker{})
}

func InTransaction(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, active := ctx.Value(txContextKey{}).(txMarker)
	return active
}

func WithoutTransaction(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, txContextKey{}, false)
}
