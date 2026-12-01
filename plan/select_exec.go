package plan

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/0xJean/tabula"
)

// --- Shared Execution Primitives ---

type rowExecution[T, S any] struct {
	d       *descriptor[T, S]
	s       tabula.Session[S]
	driver  tabula.AuthorizedSession
	bindErr error
	family  *rowFamily
	indexes []int
}

func bindRowExecution[T, S any](d *descriptor[T, S], f *rowFamily, s tabula.Session[S]) rowExecution[T, S] {
	b := rowExecution[T, S]{d: d, family: f}
	if d == nil || f == nil {
		b.bindErr = tabula.ErrStatementAuthority
		return b
	}
	if err := d.CheckSession(s); err != nil {
		b.bindErr = err
		return b
	}
	driver, ok := s.(tabula.AuthorizedSession)
	if !ok || !d.EligibleOwner(s) {
		b.bindErr = tabula.ErrStatementAuthority
		return b
	}
	b.s, b.driver = s, driver
	return b
}

func (b *rowExecution[T, S]) call(filters []string, form string, method tabula.CallMethod, bindings []Binding) (tabula.AuthorizedStatement, error) {
	if b.bindErr != nil {
		return tabula.AuthorizedStatement{}, b.bindErr
	}
	if b.family == nil {
		return tabula.AuthorizedStatement{}, tabula.ErrStatementAuthority
	}
	shape, err := b.family.variant(b.s.Unscoped(), filters, form)
	if err != nil {
		return tabula.AuthorizedStatement{}, err
	}
	bindings = append(slices.Clip(bindings), b.family.live...)
	return b.bindShape(shape, method, bindings)
}

func (b *rowExecution[T, S]) bindShape(shape *compiledShape, method tabula.CallMethod, values []Binding) (tabula.AuthorizedStatement, error) {
	return bindShapeCall(b.d, shape, b.s, method, values, b.family.meta.Quiet, false)
}

func (b *rowExecution[T, S]) run(ctx context.Context, action string, call tabula.AuthorizedStatement,
	execute func(context.Context) (int64, error),
) (int64, error) {
	return runOwnerOp(ctx, b.d, b.s, action, b.family.meta, call, execute)
}

func (b *rowExecution[T, S]) resultWidth() int {
	if b.indexes == nil {
		return len(b.d.Columns)
	}
	return len(b.indexes)
}

func (b *rowExecution[T, S]) scanResult(scan func(...any) error, dst []any, row *T) error {
	if b.indexes == nil {
		return scan(b.d.FillAddrs(dst, row)...)
	}
	for i, index := range b.indexes {
		dst[i] = b.d.Columns[index].Target(row)
	}
	return scan(dst...)
}

func (b *rowExecution[T, S]) find(ctx context.Context, call tabula.AuthorizedStatement) ([]T, error) {
	var rows []T
	dst := make([]any, b.resultWidth())
	_, err := b.run(ctx, "find", call, func(ctx context.Context) (int64, error) {
		err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			var row T
			if err := b.scanResult(scan, dst, &row); err != nil {
				return err
			}
			rows = append(rows, row)
			return nil
		})
		return int64(len(rows)), err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (b *rowExecution[T, S]) count(ctx context.Context, call tabula.AuthorizedStatement) (int64, error) {
	var total int64
	_, err := b.run(ctx, "count", call, func(ctx context.Context) (int64, error) {
		return -1, b.driver.ScanAuthorized(ctx, call, &total)
	})
	return total, err
}

func (b *rowExecution[T, S]) existsForm(ctx context.Context, form string, filters []string, values []Binding) (bool, error) {
	call, err := b.call(filters, form, tabula.CallScan, values)
	if err != nil {
		return false, err
	}
	var found bool
	_, err = b.run(ctx, "exists", call, func(ctx context.Context) (int64, error) {
		return -1, b.driver.ScanAuthorized(ctx, call, &found)
	})
	return found && err == nil, err
}

type singleMethod string

const (
	oneRow        singleMethod = "one"
	maybeOneRow   singleMethod = "maybe_one"
	firstRow      singleMethod = "first"
	maybeFirstRow singleMethod = "maybe_first"
)

func (b *rowExecution[T, S]) readSingle(ctx context.Context, policy singleRead, prefix string, method singleMethod, choice RowChoice, values []Binding) (T, bool, error) {
	var zero T
	if b.bindErr != nil {
		return zero, false, b.bindErr
	}
	if choice.Page != Unpaged || choice.Limit != 0 || choice.Offset != 0 || choice.After.order != nil {
		return zero, false, errors.New("tabula: single-row reads do not accept pagination")
	}
	first := method == firstRow || method == maybeFirstRow
	if first && policy.First == FirstDisabled || !first && !policy.Exact && !policy.unbounded {
		return zero, false, tabula.ErrOperationDenied
	}
	bounded := first || policy.Exact
	form := prefix + dataForm(choice.Order, Unpaged)
	if bounded {
		form = prefix + orderedForm(policy.form(), choice.Order)
		limit := int64(2)
		if first {
			limit = 1
		}
		values = append(slices.Clip(values), Binding{input: policy.take, value: limit})
	}
	call, err := b.call(choice.Filters, form, tabula.CallEach, values)
	if err != nil {
		return zero, false, err
	}
	var row T
	var found bool
	_, err = b.run(ctx, string(method), call, func(ctx context.Context) (int64, error) {
		var seen int64
		err := b.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
			seen++
			if seen == 1 {
				return b.scanResult(scan, make([]any, b.resultWidth()), &row)
			}
			if bounded {
				return nil
			}
			return tabula.ErrMultipleRows
		})
		switch {
		case err != nil:
			return seen, err
		case seen > 1:
			return seen, tabula.ErrMultipleRows
		case seen == 0 && (method == oneRow || method == firstRow):
			return 0, tabula.ErrNotFound
		default:
			found = seen == 1
			return seen, nil
		}
	})
	if err != nil || !found {
		return zero, false, err
	}
	return row, true, nil
}

// --- ReadPlan & BoundReadPlan ---

// ReadPlan owns a registered SELECT and its optional list, pagination, count,
// existence, and bounded single-row forms.
type ReadPlan[T, S any] struct {
	owner   *descriptor[T, S]
	indexes []int
	family  *rowFamily
	single  singleRead
	list    *readListPlan
}

// DefineRead registers a typed SELECT. It panics on declaration errors.
func DefineRead[T, S any](out *tabula.View[T, S], name string, query ReadSelect, observe ...tabula.StatementOption) *ReadPlan[T, S] {
	p, err := TryDefineRead(out, name, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineRead registers the complete SELECT or returns a declaration error.
func TryDefineRead[T, S any](out *tabula.View[T, S], name string, query ReadSelect, observe ...tabula.StatementOption) (*ReadPlan[T, S], error) {
	return compileReadPlan(planView(out), nil, name, query, observe)
}

// DefineTableRead applies SELECT clauses to fields of a single mapped source.
// The selection supplies the result fields and their decoders. Pass a query
// starting with Select() and supply clauses such as Where, OrderBy and WithList.
func DefineTableRead[T, S any](src RowSource[T, S], name string, columns TableSelection, query ReadSelect, observe ...tabula.StatementOption) *ReadPlan[T, S] {
	p, err := TryDefineTableRead(src, name, columns, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineTableRead registers the complete table-backed read or returns a
// declaration error. The source and selection already define FROM and SELECT.
func TryDefineTableRead[T, S any](src RowSource[T, S], name string, columns TableSelection, query ReadSelect, observe ...tabula.StatementOption) (*ReadPlan[T, S], error) {
	if src.owner == nil || src.rel == nil {
		return nil, fmt.Errorf("tabula: DefineTableRead requires a declared row source")
	}
	if query.from != nil || len(query.project) != 0 || len(query.joins) != 0 {
		return nil, fmt.Errorf("tabula: DefineTableRead supplies its own projection and single FROM occurrence")
	}
	indexes, projections, err := src.tableProjection(columns)
	if err != nil {
		return nil, err
	}
	query.from, query.project = src, projections
	return compileReadPlan(src.owner, indexes, name, query, observe)
}

// Cursor checks manually encoded projected order values against this plan.
// Include every term in declaration order, including nullable join keys.
func (p *ReadPlan[T, S]) Cursor(order string, terms ...CursorValue) (RowCursor, error) {
	if p == nil || p.list == nil || !p.list.page.pages.Keyset || p.list.page.orders[order] == nil {
		return RowCursor{}, fmt.Errorf("tabula: unknown keyset order")
	}
	return cursorForOrder(p.list.page.orders[order], terms)
}

// CursorFrom obtains the boundary from the decoded projected values of row.
// It uses the compiled descriptor indexes, including partial table selections.
func (p *ReadPlan[T, S]) CursorFrom(order string, row T) (RowCursor, error) {
	if p == nil || p.list == nil || !p.list.page.pages.Keyset || p.list.page.orders[order] == nil {
		return RowCursor{}, fmt.Errorf("tabula: unknown keyset order")
	}
	return cursorFromRow(p.owner, p.list.page.orders[order], row)
}

// BoundReadPlan executes registered read shapes on one authorized session.
type BoundReadPlan[T, S any] struct {
	rowExecution[T, S]
	single singleRead
	list   *readListPlan
}

// Bind attaches the read plan to a session issued for its registry.
func (p *ReadPlan[T, S]) Bind(s tabula.Session[S]) *BoundReadPlan[T, S] {
	if p == nil || p.owner == nil {
		var bound BoundReadPlan[T, S]
		bound.bindErr = tabula.ErrStatementAuthority
		return &bound
	}
	exec := bindRowExecution(p.owner, p.family, s)
	exec.indexes = p.indexes
	return &BoundReadPlan[T, S]{exec, p.single, p.list}
}

// Find executes the fixed SELECT and returns all decoded rows.
func (b *BoundReadPlan[T, S]) Find(ctx context.Context, values ...Binding) ([]T, error) {
	if b == nil {
		return nil, tabula.ErrStatementAuthority
	}
	call, err := b.call(nil, "data", tabula.CallEach, values)
	if err != nil {
		return nil, err
	}
	return b.find(ctx, call)
}

func (b *BoundReadPlan[T, S]) singleRow(ctx context.Context, method singleMethod, values []Binding) (T, bool, error) {
	if b == nil || b.family == nil {
		var zero T
		return zero, false, tabula.ErrStatementAuthority
	}
	return b.readSingle(ctx, b.single, "", method, RowChoice{}, values)
}

// One returns the only result row of the fixed SELECT.
func (b *BoundReadPlan[T, S]) One(ctx context.Context, values ...Binding) (T, error) {
	row, _, err := b.singleRow(ctx, oneRow, values)
	return row, err
}

// MaybeOne returns the only result row and true, or zero, false, nil when empty.
func (b *BoundReadPlan[T, S]) MaybeOne(ctx context.Context, values ...Binding) (T, bool, error) {
	return b.singleRow(ctx, maybeOneRow, values)
}

// First returns the first result under the declared first-row policy.
func (b *BoundReadPlan[T, S]) First(ctx context.Context, values ...Binding) (T, error) {
	row, _, err := b.singleRow(ctx, firstRow, values)
	return row, err
}

// MaybeFirst returns the first result and true, or zero, false, nil when empty.
func (b *BoundReadPlan[T, S]) MaybeFirst(ctx context.Context, values ...Binding) (T, bool, error) {
	return b.singleRow(ctx, maybeFirstRow, values)
}

func (b *BoundReadPlan[T, S]) checkList(summary bool) error {
	if b == nil {
		return tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return b.bindErr
	}
	if b.list == nil || summary && !b.list.exact {
		return tabula.ErrOperationDenied
	}
	return nil
}

func (b *BoundReadPlan[T, S]) singleListRow(ctx context.Context, method singleMethod, choice RowChoice, values []Binding) (T, bool, error) {
	var zero T
	if err := b.checkList(false); err != nil {
		return zero, false, err
	}
	if err := b.list.page.checkOrder(choice.Order); err != nil {
		return zero, false, err
	}
	return b.readSingle(ctx, b.list.single, "list.", method, choice, values)
}

// OneFor returns the only row matching the selected list filters and order.
func (b *BoundReadPlan[T, S]) OneFor(ctx context.Context, choice RowChoice, values ...Binding) (T, error) {
	row, _, err := b.singleListRow(ctx, oneRow, choice, values)
	return row, err
}

// MaybeOneFor returns the only row matching the list choice, or zero, false, nil.
func (b *BoundReadPlan[T, S]) MaybeOneFor(ctx context.Context, choice RowChoice, values ...Binding) (T, bool, error) {
	return b.singleListRow(ctx, maybeOneRow, choice, values)
}

// FirstFor returns the first row matching the list choice under the first-row policy.
func (b *BoundReadPlan[T, S]) FirstFor(ctx context.Context, choice RowChoice, values ...Binding) (T, error) {
	row, _, err := b.singleListRow(ctx, firstRow, choice, values)
	return row, err
}

// MaybeFirstFor returns the first row matching the list choice, or zero, false, nil.
func (b *BoundReadPlan[T, S]) MaybeFirstFor(ctx context.Context, choice RowChoice, values ...Binding) (T, bool, error) {
	return b.singleListRow(ctx, maybeFirstRow, choice, values)
}

func (b *BoundReadPlan[T, S]) pageShape(choice RowChoice, values []Binding) (*compiledShape, []Binding, error) {
	if err := b.checkList(false); err != nil {
		return nil, nil, err
	}
	if err := b.list.page.checkOrder(choice.Order); err != nil {
		return nil, nil, err
	}
	shape, err := b.family.variant(b.s.Unscoped(), choice.Filters, "list."+dataForm(choice.Order, choice.Page))
	if err != nil {
		return nil, nil, err
	}
	values, err = b.list.page.addPage(choice, slices.Clip(values))
	return shape, values, err
}

// Page executes one registered list data shape. Find retains the fixed read.
func (b *BoundReadPlan[T, S]) Page(ctx context.Context, choice RowChoice, values ...Binding) ([]T, error) {
	shape, values, err := b.pageShape(choice, values)
	if err != nil {
		return nil, err
	}
	call, err := b.bindShape(shape, tabula.CallEach, append(values, b.family.live...))
	if err != nil {
		return nil, err
	}
	return b.find(ctx, call)
}

// Count returns the exact filtered unpaged result cardinality. Bind only
// inputs retained by the summary. It requires WithList with ExactCount.
func (b *BoundReadPlan[T, S]) Count(ctx context.Context, filters []string, values ...Binding) (int64, error) {
	if err := b.checkList(true); err != nil {
		return 0, err
	}
	call, err := b.call(filters, "list.count", tabula.CallScan, values)
	if err != nil {
		return 0, err
	}
	return b.count(ctx, call)
}

// Exists reports whether a visible row satisfies the selected list filters.
// It requires WithList with WithExists.
func (b *BoundReadPlan[T, S]) Exists(ctx context.Context, filters []string, values ...Binding) (bool, error) {
	if err := b.checkList(false); err != nil {
		return false, err
	}
	if !b.list.exists {
		return false, tabula.ErrOperationDenied
	}
	return b.existsForm(ctx, "list.exists", filters, values)
}

// List returns a page and exact unpaged cardinality, or no partial result on
// failure. Both shapes validate before I/O and independently adapt the original
// bindings. Choose a transaction snapshot when both reads must see one state.
func (b *BoundReadPlan[T, S]) List(ctx context.Context, choice RowChoice, values ...Binding) ([]T, int64, error) {
	if err := b.checkList(true); err != nil {
		return nil, 0, err
	}
	data, values, err := b.pageShape(choice, values)
	if err != nil {
		return nil, 0, err
	}
	count, err := b.family.variant(b.s.Unscoped(), choice.Filters, "list.count")
	if err != nil {
		return nil, 0, err
	}
	values = append(values, b.family.live...)
	bindings, err := readPairBindings(values, data, count)
	if err != nil {
		return nil, 0, err
	}
	dataCall, err := b.bindShape(data, tabula.CallEach, bindings[0])
	if err != nil {
		return nil, 0, err
	}
	countCall, err := b.bindShape(count, tabula.CallScan, bindings[1])
	if err != nil {
		return nil, 0, err
	}
	total, err := b.count(ctx, countCall)
	if err != nil {
		return nil, 0, err
	}
	rows, err := b.find(ctx, dataCall)
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

// Check original identities and the union before selecting either dense layout.
// Reused values stay canonical; neither driver's adapted arguments are reused.
func readPairBindings(values []Binding, shapes ...*compiledShape) ([][]Binding, error) {
	required := make(map[*typedInput]bool)
	for _, shape := range shapes {
		for _, input := range shape.layout.order {
			if input.fixed == nil {
				required[input] = false
			}
		}
	}
	for _, value := range values {
		seen, ok := required[value.input]
		if !ok {
			return nil, fmt.Errorf("tabula: binding does not belong to this list")
		}
		if seen {
			return nil, fmt.Errorf("tabula: duplicate binding for %q", value.input.name)
		}
		if value.err != nil {
			return nil, fmt.Errorf("tabula: encode input %q: %w", value.input.name, value.err)
		}
		required[value.input] = true
	}
	result := make([][]Binding, len(shapes))
	for i, shape := range shapes {
		for _, input := range shape.layout.order {
			if input.fixed == nil && !required[input] {
				return nil, fmt.Errorf("tabula: missing binding for %q", input.name)
			}
		}
		for _, value := range values {
			if _, ok := shape.layout.positions[value.input]; ok {
				result[i] = append(result[i], value)
			}
		}
	}
	return result, nil
}

// --- ExistsPlan ---

// ExistsPlan owns an independent boolean probe on a physical row source.
// Each selected filter and scope has one registered statement.
type ExistsPlan[S any] struct {
	bind func(tabula.Session[S]) *BoundExistsPlan[S]
}

// DefineExists registers a SELECT EXISTS for the source's visible rows.
// It panics on a declaration error.
func DefineExists[T, S any](src RowSource[T, S], name string, filter RowFilter) *ExistsPlan[S] {
	p, err := TryDefineExists(src, name, filter)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineExists registers every allowed existence probe on the source
// table. A rejected declaration publishes no shapes.
func TryDefineExists[T, S any](src RowSource[T, S], name string, filter RowFilter) (*ExistsPlan[S], error) {
	if src.owner == nil || src.rel == nil {
		return nil, fmt.Errorf("tabula: DefineExists requires a declared row source")
	}
	owner := src.owner
	sources := []rowSource{src.rowSource}
	if filter.Where.part != nil {
		extra, err := queryExpressionSources(filter.Where.part)
		if err != nil {
			return nil, err
		}
		sources = uniqueQuerySources(append(sources, extra...))
	}
	for _, opt := range filter.Optional {
		extra, err := queryExpressionSources(opt.When.part)
		if err != nil {
			return nil, err
		}
		sources = uniqueQuerySources(append(sources, extra...))
	}
	family, err := compileSourceFamily(owner, name, sources, filter, []string{"exists"}, nil,
		func(c *typedCompiler, _ string, predicates []Pred) (string, tabula.StatementShape, error) {
			root, err := newQueryBlock(nil, owner.Issuer)
			if err != nil {
				return "", tabula.StatementShape{}, err
			}
			ctx := &statementContext{compiler: c, block: root, position: statementRoot}
			return Select().From(src).Where(predicates...).renderSimpleExists(ctx)
		})
	if err != nil {
		return nil, err
	}
	return &ExistsPlan[S]{bind: func(s tabula.Session[S]) *BoundExistsPlan[S] {
		read := bindRowExecution(owner, family, s)
		return &BoundExistsPlan[S]{exists: func(ctx context.Context, filters []string, values []Binding) (bool, error) {
			return read.existsForm(ctx, "exists", filters, values)
		}}
	}}, nil
}

// BoundExistsPlan executes the existence probe on one authorized session.
type BoundExistsPlan[S any] struct {
	exists func(context.Context, []string, []Binding) (bool, error)
}

// Bind attaches the probe to a session issued for the source registry.
func (p *ExistsPlan[S]) Bind(s tabula.Session[S]) *BoundExistsPlan[S] {
	if p == nil || p.bind == nil {
		return &BoundExistsPlan[S]{}
	}
	return p.bind(s)
}

// Exists reports whether a visible row matches the selected filters.
// Supply only the bindings used by those filters.
func (b *BoundExistsPlan[S]) Exists(ctx context.Context, filters []string, values ...Binding) (bool, error) {
	if b == nil || b.exists == nil {
		return false, tabula.ErrStatementAuthority
	}
	return b.exists(ctx, filters, values)
}
