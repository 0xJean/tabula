package plan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/0xJean/tabula"
	"github.com/stretchr/testify/require"
)

func TestSingleFormRegistration(t *testing.T) {
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{})
	table := tabula.DefinePlanSource(reg, tabula.TableSpec[typedItem, int64]{Name: "public.items", RelationScope: tabula.ByRLS()})
	src := MapTable(table).As("i")
	out := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	id := FieldOf(src.Rel(), "id", Int8())
	project := Project(Output(out, "id", Int8()), id.Expr())
	both := ReadForms{Exact: true, First: OrderedFirst}
	ordered := ReadListSpec{
		Optional:   []RowPredicate{{Name: "by_id", When: Eq(id.Expr(), Input("id", Int8()).Expr())}},
		Orders:     []RowOrder{{Name: "forward", Terms: []RowTerm{Asc(id)}}},
		Forms:      both,
		ExactCount: true,
		Budget:     7, // 1 fixed (data) + 2*3 list (data, count, single_first) = 7
	}
	DefineRead(out, "ordered", Select(project).From(src).WithList(ordered))
	before := out.Definition()
	require.Len(t, before.StatementShapes, 7)
	single, data := "ordered.rls.list.single_first.sort.forward.where.by_id", "ordered.rls.list.data.sort.forward.where.by_id"
	require.Equal(t, before.Statements[data]+` LIMIT CAST($2 AS "pg_catalog"."int8")`, before.Statements[single])
	want := before.StatementShapes[data]
	want.Inputs = append(want.Inputs, tabula.ShapeInput{Name: "@2:@take", Type: typeID(Int8()).Qualified()})
	require.Equal(t, want, before.StatementShapes[single])

	base := Select(project).From(src)
	for _, tc := range []struct {
		name string
		mode ReadForms
		want string
	}{
		{"exact", ReadForms{Exact: true}, "single"},
		{"first", ReadForms{First: UnorderedFirst}, "firstrow"},
		{"both", ReadForms{Exact: true, First: UnorderedFirst}, "single_first"},
	} {
		DefineRead(out, tc.name, base.WithForms(tc.mode))
		d := out.Definition()
		require.Equal(t, d.Statements[tc.name+".rls.data"]+` LIMIT CAST($1 AS "pg_catalog"."int8")`, d.Statements[tc.name+".rls."+tc.want])
	}
	DefineRead(out, "original", base)
	before = out.Definition()
	require.NotContains(t, before.StatementShapes, "original.rls.single_first")
	ordered.Budget--
	p, err := TryDefineRead(out, "budget", base.WithList(ordered))
	require.Nil(t, p)
	require.ErrorContains(t, err, "exceeds 6 shapes")
	for _, invalid := range []ReadForms{{First: UnorderedFirst}, {First: FirstMode(99)}} {
		badSpec := ordered
		badSpec.Forms = invalid
		p, err = TryDefineRead(out, "invalid", base.WithList(badSpec))
		require.Nil(t, p)
		require.Error(t, err)
	}
	j, err := TryDefineRead(out, "invalid", base.WithForms(ReadForms{First: OrderedFirst}))
	require.Nil(t, j)
	require.ErrorContains(t, err, "OrderedFirst")
	require.Equal(t, before, out.Definition())

	// Seven optional filters with data+count+single exceed the 256 default budget.
	many := ReadListSpec{ExactCount: true, Forms: ReadForms{Exact: true}}
	for i := range 7 {
		many.Optional = append(many.Optional, RowPredicate{Name: fmt.Sprintf("filter_%d", i), When: IsNull(id.Expr())})
	}
	p, err = TryDefineRead(out, "too_many", base.WithList(many))
	require.Nil(t, p)
	require.ErrorContains(t, err, "exceeds 256 shapes")
	require.Equal(t, before, out.Definition())
}

type singleReadSession struct {
	routineSession
	matches, visited, scanned int
	scanErr, finalErr         error
	opened                    []tabula.AuthorizedSQL
}

func (s *singleReadSession) EachAuthorized(ctx context.Context, call tabula.AuthorizedStatement, visit func(func(...any) error) error) error {
	stmt, err := s.authority.Open(s, tabula.CallEach, call)
	if err != nil {
		return err
	}
	s.opened = append(s.opened, stmt)
	s.visited, s.scanned = 0, 0
	n := s.matches
	if strings.Contains(stmt.Query, " LIMIT ") {
		n = min(n, int(stmt.Args[len(stmt.Args)-1].(int64)))
	}
	for i := range n {
		s.visited++
		err := visit(func(dest ...any) error {
			s.scanned++
			*dest[0].(*int64) = int64(i + 1)
			return s.scanErr
		})
		if err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.finalErr
}

func TestSingleReadSelectionAndErrors(t *testing.T) {
	ctx := t.Context()
	mapped := errors.New("read failed")
	reg := tabula.NewRegistry(tabula.RegistryConfig[customTenant]{Errors: tabula.ErrorPolicy{Classify: func(_ context.Context, err error) error {
		return errors.Join(mapped, err)
	}}})
	table := tabula.DefinePlanSource(reg, tabula.TableSpec[typedItem, int64]{Name: "public.items", RelationScope: tabula.Global()})
	src := MapTable(table).As("i")
	rel := src.Rel()
	out := tabula.DefineView(reg, tabula.ViewSpec[typedResult]{Name: "entries"})
	id := FieldOf(rel, "id", Int8())
	project := Project(Output(out, "id", Int8()), id.Expr())
	base := Select(project).From(src)
	s := &singleReadSession{routineSession: routineSession{authority: reg.SQLAuthority()}}
	plain := DefineRead(out, "plain", base.WithList(ReadListSpec{})).Bind(s)
	firstOnly := DefineRead(out, "first_only", base.WithList(ReadListSpec{Forms: ReadForms{First: UnorderedFirst}})).Bind(s)
	spec := ReadListSpec{Orders: []RowOrder{{Name: "next", Terms: []RowTerm{Asc(id)}}}, Pages: RowPages{Keyset: true, MaxLimit: 1}}
	paged := DefineRead(out, "paged", base.WithList(spec))
	boundedSpec := spec
	boundedSpec.Forms = ReadForms{Exact: true, First: OrderedFirst}
	both := DefineRead(out, "bounded", base.WithList(boundedSpec)).Bind(s)
	ordered := RowChoice{Order: "next"}

	require.ErrorIs(t, tabula.ErrNotFound, sql.ErrNoRows)
	one, err := both.OneFor(ctx, ordered)
	require.Zero(t, one)
	require.ErrorIs(t, err, tabula.ErrNotFound)
	require.ErrorIs(t, err, sql.ErrNoRows)
	maybe, found, err := both.MaybeOneFor(ctx, ordered)
	require.NoError(t, err)
	require.False(t, found)
	require.Zero(t, maybe)
	s.matches = 4
	_, err = both.OneFor(ctx, ordered)
	require.ErrorIs(t, err, tabula.ErrMultipleRows)
	require.Equal(t, 2, s.visited)
	last := s.opened[len(s.opened)-1]
	require.Equal(t, "entries.bounded.global.list.single_first.sort.next", last.Key)
	require.Equal(t, []any{int64(2)}, last.Args)
	first, err := both.FirstFor(ctx, ordered)
	require.NoError(t, err)
	require.Equal(t, typedResult{ID: 1}, first)
	require.Equal(t, 1, s.visited)
	optional, found, err := both.MaybeFirstFor(ctx, ordered)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, first, optional)
	require.Equal(t, last.Key, s.opened[len(s.opened)-1].Key)
	require.Equal(t, []any{int64(1)}, s.opened[len(s.opened)-1].Args)
	for _, b := range []*BoundReadPlan[typedResult, customTenant]{plain, firstOnly} {
		maybe, found, err = b.MaybeOneFor(ctx, RowChoice{})
		require.ErrorIs(t, err, tabula.ErrMultipleRows)
		require.False(t, found)
		require.Zero(t, maybe)
		require.Equal(t, 2, s.visited)
		require.Equal(t, 1, s.scanned)
		require.NotContains(t, s.opened[len(s.opened)-1].Query, "LIMIT")
	}
	s.matches = 1
	fail := errors.New("scan failure")
	s.scanErr = fail
	maybe, found, err = both.MaybeFirstFor(ctx, ordered)
	require.ErrorIs(t, err, fail)
	require.ErrorIs(t, err, mapped)
	require.False(t, found)
	require.Zero(t, maybe)
	s.scanErr, s.finalErr = nil, errors.New("late cursor failure")
	for _, n := range []int{0, 1, 2} {
		s.matches = n
		maybe, found, err = both.MaybeOneFor(ctx, ordered)
		require.ErrorIs(t, err, s.finalErr)
		require.ErrorIs(t, err, mapped)
		require.False(t, found)
		require.Zero(t, maybe)
	}

	before := len(s.opened)
	cursor, err := paged.Cursor("next", At(id, 1))
	require.NoError(t, err)
	for _, choice := range []RowChoice{
		{Order: "next", Page: FirstPage, Limit: 1}, {Order: "next", Limit: 1},
		{Order: "next", Offset: 1}, {Order: "next", After: cursor}, {Order: "missing"}, {},
	} {
		_, err = both.OneFor(ctx, choice)
		require.Error(t, err)
		_, _, err = both.MaybeFirstFor(ctx, choice)
		require.Error(t, err)
	}
	_, err = both.FirstFor(ctx, ordered, BindValue(Input("@take", Int8()), 10))
	require.Error(t, err)
	_, err = plain.FirstFor(ctx, RowChoice{})
	require.ErrorIs(t, err, tabula.ErrOperationDenied)
	_, err = paged.Bind(s).OneFor(ctx, ordered)
	require.ErrorIs(t, err, tabula.ErrOperationDenied)
	lock := ForRows(ForUpdate, rel, SkipLocked)
	locked := DefineRead(out, "locked", base.Lock(lock)).Bind(s)
	_, _, err = locked.MaybeOne(ctx)
	require.ErrorIs(t, err, tabula.ErrOperationDenied)
	s.readOnly = true
	locked = DefineRead(out, "limited_lock", base.Lock(lock).WithForms(ReadForms{First: UnorderedFirst})).Bind(s)
	_, err = locked.First(ctx)
	require.ErrorIs(t, err, tabula.ErrReadOnly)
	require.Len(t, s.opened, before)
}
