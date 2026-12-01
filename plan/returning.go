package plan

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/0xJean/tabula"
)

// ReturningPlan owns a complete write and its ordered result decoder. It
// offers All and Iter without rewriting the mutation with a read-style LIMIT.
type ReturningPlan[T, S any] struct {
	owner   *descriptor[T, S]
	indexes []int
	family  *rowFamily
	batch   *writeBatch
}

// DefineReturning registers a write result. A read-only SELECT is rejected,
// even if supplied through the sealed ResultStatement interface.
func DefineReturning[T, S any](out *tabula.View[T, S], name string, query ResultStatement, observe ...tabula.StatementOption) *ReturningPlan[T, S] {
	p, err := TryDefineReturning(out, name, query, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineReturning atomically registers all write-result forms.
func TryDefineReturning[T, S any](out *tabula.View[T, S], name string, query ResultStatement, observe ...tabula.StatementOption) (*ReturningPlan[T, S], error) {
	owner := planView(out)
	if owner == nil || isNilBound(query) {
		return nil, fmt.Errorf("tabula: DefineReturning requires an output view and result statement")
	}
	return compileReturning(owner, nil, name, query.resultNode(), observe)
}

func compileReturning[T, S any](owner *descriptor[T, S], indexes []int, name string, node statementNode,
	observe []tabula.StatementOption,
) (*ReturningPlan[T, S], error) {
	nodes := map[string]statementNode{"write": node}
	var batch *writeBatch
	unscoped := false
	spec := RowFilter{Observe: observe}
	if write, ok := node.(writeDeclaration); ok {
		var err error
		nodes, batch, err = writeForms(write)
		if err != nil {
			return nil, err
		}
		unscoped = write.unscoped
	}
	if read, ok := node.(ReadSelect); ok {
		if read.list != nil || read.forms != (ReadForms{}) {
			return nil, fmt.Errorf("tabula: write results cannot contain read execution families")
		}
		spec.AllowUnscoped = read.unscoped
	}
	family, err := compileWriteFamily(owner, indexes, name, nodes, unscoped, spec, true)
	if err != nil {
		return nil, err
	}
	return &ReturningPlan[T, S]{owner: owner, indexes: slices.Clone(indexes), family: family, batch: batch}, nil
}

// DefineTableReturning decodes selected target fields into the mapped table's
// row type. Unselected fields retain their Go zero values.
func DefineTableReturning[T, S any](source RowSource[T, S], name string, query WriteStatement,
	selection TableSelection, observe ...tabula.StatementOption,
) *ReturningPlan[T, S] {
	p, err := TryDefineTableReturning(source, name, query, selection, observe...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineTableReturning registers a partial mapped write result atomically.
func TryDefineTableReturning[T, S any](source RowSource[T, S], name string, query WriteStatement,
	selection TableSelection, observe ...tabula.StatementOption,
) (*ReturningPlan[T, S], error) {
	if source.owner == nil || isNilBound(query) {
		return nil, fmt.Errorf("tabula: mapped RETURNING requires a declared source and write")
	}
	n, ok := query.writeNode().(writeDeclaration)
	if !ok || n.target.rel != source.rel {
		return nil, fmt.Errorf("tabula: mapped RETURNING source must be the write target")
	}
	indexes, projections, err := source.tableProjection(selection)
	if err != nil {
		return nil, err
	}
	n.returning = projections
	return compileReturning(source.owner, indexes, name, n, observe)
}

func (n writeDeclaration) queryDeclaredFields() []queryResultField {
	return (ReadSelect{project: n.returning}).queryDeclaredFields()
}

// BoundReturningPlan executes one registered write result using an operation
// savepoint. It requires tabula.OperationSession before any database I/O.
type BoundReturningPlan[T, S any] struct {
	rowExecution[T, S]
	plan *ReturningPlan[T, S]
}

// Bind attaches a returning plan to one authorized session.
func (p *ReturningPlan[T, S]) Bind(session tabula.Session[S]) *BoundReturningPlan[T, S] {
	if p == nil || p.owner == nil {
		return &BoundReturningPlan[T, S]{rowExecution: rowExecution[T, S]{bindErr: tabula.ErrStatementAuthority}}
	}
	execution := bindRowExecution(p.owner, p.family, session)
	execution.indexes = p.indexes
	return &BoundReturningPlan[T, S]{rowExecution: execution, plan: p}
}

func (b *BoundReturningPlan[T, S]) prepare(form string, filters []string, values []Binding) (writeChunk, error) {
	if b == nil || b.plan == nil {
		return writeChunk{}, tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return writeChunk{}, b.bindErr
	}
	shape, err := b.family.variant(b.s.Unscoped(), filters, form)
	if err != nil {
		return writeChunk{}, err
	}
	values = writeBindings(shape, values, b.family.live)
	if err := validateWriteBindings(b.d, b.s, shape, tabula.CallReturningEach, values); err != nil {
		return writeChunk{}, err
	}
	return writeChunk{shape, values}, nil
}

// All decodes every returned row or returns no partial result on failure. The
// operation rolls back on database, cancellation or client decoding errors.
func (b *BoundReturningPlan[T, S]) All(ctx context.Context, values ...Binding) ([]T, error) {
	chunk, err := b.prepare("write", nil, values)
	if err != nil {
		return nil, err
	}
	return b.all(ctx, []writeChunk{chunk})
}

func (b *BoundReturningPlan[T, S]) all(ctx context.Context, chunks []writeChunk) ([]T, error) {
	var rows []T
	err := b.withResults(ctx, chunks, func(row T) bool {
		rows = append(rows, row)
		return true
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (b *BoundReturningPlan[T, S]) withResults(ctx context.Context, chunks []writeChunk, yield func(T) bool) error {
	if len(chunks) == 0 {
		return nil
	}
	operation, ok := b.s.(tabula.OperationSession[S])
	if !ok {
		return tabula.ErrOperationRequired
	}
	return operation.WithinOperation(ctx, func(ctx context.Context, session tabula.Session[S]) (err error) {
		stopped := false
		defer func() {
			if err == nil {
				err = ctx.Err()
			}
			if err != nil && stopped {
				err = errors.Join(tabula.ErrUnobservedWrite, err)
			}
		}()
		child := b.plan.Bind(session)
		if child.bindErr != nil {
			return child.bindErr
		}
		for _, chunk := range chunks {
			call, err := child.bindShape(chunk.shape, tabula.CallReturningEach, chunk.values)
			if err != nil {
				return err
			}
			dest := make([]any, child.resultWidth())
			_, err = child.run(ctx, "returning", call, func(ctx context.Context) (int64, error) {
				var count int64
				err := child.driver.EachAuthorized(ctx, call, func(scan func(...any) error) error {
					if stopped {
						return nil
					}
					var row T
					if err := child.scanResult(scan, dest, &row); err != nil {
						return err
					}
					count++
					stopped = !yield(row)
					return nil
				})
				return count, err
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Iter streams the one write result. Early break stops decoding and yielding,
// then drains the statement to observe completion or failure.
func (b *BoundReturningPlan[T, S]) Iter(ctx context.Context, values ...Binding) iter.Seq2[T, error] {
	return b.iter(ctx, "write", nil, values)
}

func (b *BoundReturningPlan[T, S]) iter(ctx context.Context, form string, filters []string, values []Binding) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		chunk, err := b.prepare(form, filters, values)
		stopped := false
		if err == nil {
			err = b.withResults(ctx, []writeChunk{chunk}, func(row T) bool {
				stopped = !yield(row, nil)
				return !stopped
			})
		}
		if err != nil && !stopped {
			var zero T
			yield(zero, err)
		}
	}
}

// AllBatch returns every batch result with all-or-error rollback.
func (b *BoundReturningPlan[T, S]) AllBatch(ctx context.Context, rows [][]Binding, values ...Binding) ([]T, error) {
	if b == nil || b.plan == nil {
		return nil, tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return nil, b.bindErr
	}
	if b.plan.batch == nil {
		return nil, tabula.ErrOperationDenied
	}
	chunks, err := b.plan.batch.prepare(b.family, b.s.Unscoped(), rows, values)
	if err != nil {
		return nil, err
	}
	for _, chunk := range chunks {
		if err := validateWriteBindings(b.d, b.s, chunk.shape, tabula.CallReturningEach, chunk.values); err != nil {
			return nil, err
		}
	}
	return b.all(ctx, chunks)
}

// MutationReturningPlan owns a finite set/filter family and one result decoder.
// Each choice executes exactly one UPDATE or DELETE with RETURNING.
type MutationReturningPlan[T, S any] struct {
	plan    *ReturningPlan[T, S]
	command string
}

// DefineUpdateReturning registers finite assignment/filter choices with a
// result projection. Sets is a slice; projections are the sole variadic input.
func DefineUpdateReturning[R, T, S any](source RowSource[R, S], out *tabula.View[T, S], name string,
	spec MutationSpec, sets []RowSet, projections ...Projection,
) *MutationReturningPlan[T, S] {
	p, err := TryDefineUpdateReturning(source, out, name, spec, sets, projections...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineUpdateReturning registers all UPDATE RETURNING choices atomically.
func TryDefineUpdateReturning[R, T, S any](source RowSource[R, S], out *tabula.View[T, S], name string,
	spec MutationSpec, sets []RowSet, projections ...Projection,
) (*MutationReturningPlan[T, S], error) {
	return compileMutationReturning(source, out, name, spec, sets, projections, "UPDATE")
}

// DefineDeleteReturning registers physical deletion with finite filter choices.
func DefineDeleteReturning[R, T, S any](source RowSource[R, S], out *tabula.View[T, S], name string,
	spec MutationSpec, projections ...Projection,
) *MutationReturningPlan[T, S] {
	p, err := TryDefineDeleteReturning(source, out, name, spec, projections...)
	if err != nil {
		panic(err)
	}
	return p
}

// TryDefineDeleteReturning registers all DELETE RETURNING choices atomically.
func TryDefineDeleteReturning[R, T, S any](source RowSource[R, S], out *tabula.View[T, S], name string,
	spec MutationSpec, projections ...Projection,
) (*MutationReturningPlan[T, S], error) {
	return compileMutationReturning(source, out, name, spec, nil, projections, "DELETE")
}

func compileMutationReturning[R, T, S any](source RowSource[R, S], out *tabula.View[T, S], name string,
	spec MutationSpec, sets []RowSet, projections []Projection, command string,
) (*MutationReturningPlan[T, S], error) {
	owner := planView(out)
	if source.owner == nil || owner == nil || spec.Where.part == nil {
		return nil, fmt.Errorf("tabula: mutation RETURNING requires a source, output and fixed predicate")
	}
	base := newWriteDeclaration(source, command)
	base.where, base.version, base.returning = []Pred{spec.Where}, spec.Version, slices.Clone(projections)
	nodes := make(map[string]statementNode)
	if command == "DELETE" {
		nodes["delete"] = base
	} else {
		for _, set := range sets {
			if !rowLabel(set.Name) || len(set.Assignments) == 0 || nodes["set."+set.Name] != nil {
				return nil, fmt.Errorf("tabula: invalid or duplicate RETURNING assignment set")
			}
			n := base
			n.set = slices.Clone(set.Assignments)
			nodes["set."+set.Name] = n
		}
	}
	family, err := compileWriteFamily(owner, nil, name, nodes, false, spec.RowFilter, true)
	if err != nil {
		return nil, err
	}
	return &MutationReturningPlan[T, S]{plan: &ReturningPlan[T, S]{owner: owner, family: family}, command: command}, nil
}

// BoundMutationReturningPlan executes the permitted set/filter choices.
type BoundMutationReturningPlan[T, S any] struct {
	bound   *BoundReturningPlan[T, S]
	command string
}

// Bind attaches a finite mutation result family to one session.
func (p *MutationReturningPlan[T, S]) Bind(session tabula.Session[S]) *BoundMutationReturningPlan[T, S] {
	if p == nil {
		return &BoundMutationReturningPlan[T, S]{}
	}
	return &BoundMutationReturningPlan[T, S]{bound: p.plan.Bind(session), command: p.command}
}

// UpdateMany returns the new rows from the selected assignment/filter choice.
func (b *BoundMutationReturningPlan[T, S]) UpdateMany(ctx context.Context, set string, filters []string, values ...Binding) ([]T, error) {
	return b.all(ctx, "UPDATE", "set."+set, filters, values)
}

// DeleteMany returns the old rows deleted by the selected filter choice.
func (b *BoundMutationReturningPlan[T, S]) DeleteMany(ctx context.Context, filters []string, values ...Binding) ([]T, error) {
	return b.all(ctx, "DELETE", "delete", filters, values)
}

func (b *BoundMutationReturningPlan[T, S]) all(ctx context.Context, command, form string, filters []string, values []Binding) ([]T, error) {
	if b == nil || b.bound == nil || b.command != command {
		return nil, tabula.ErrOperationDenied
	}
	chunk, err := b.bound.prepare(form, filters, values)
	if err != nil {
		return nil, err
	}
	return b.bound.all(ctx, []writeChunk{chunk})
}

// UpdateIter streams new rows from the selected UPDATE with operation cleanup.
func (b *BoundMutationReturningPlan[T, S]) UpdateIter(ctx context.Context, set string, filters []string, values ...Binding) iter.Seq2[T, error] {
	return b.iter(ctx, "UPDATE", "set."+set, filters, values)
}

// DeleteIter streams old rows from the selected physical DELETE.
func (b *BoundMutationReturningPlan[T, S]) DeleteIter(ctx context.Context, filters []string, values ...Binding) iter.Seq2[T, error] {
	return b.iter(ctx, "DELETE", "delete", filters, values)
}

func (b *BoundMutationReturningPlan[T, S]) iter(ctx context.Context, command, form string, filters []string, values []Binding) iter.Seq2[T, error] {
	if b == nil || b.bound == nil || b.command != command {
		return func(yield func(T, error) bool) { var zero T; yield(zero, tabula.ErrOperationDenied) }
	}
	return b.bound.iter(ctx, form, filters, values)
}
