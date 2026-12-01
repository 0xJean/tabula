package plan

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"

	"github.com/0xJean/tabula"
)

// --- WritePlan & BoundWritePlan ---

// WritePlan is a registered count-only write. Binding never changes its SQL.
type WritePlan[S any] struct {
	family   *rowFamily
	batch    *writeBatch
	hasSets  bool
	bind     func(tabula.Session[S]) *BoundWritePlan[S]
	bindCall func(tabula.Session[S], *compiledShape, tabula.CallMethod, []Binding) (tabula.AuthorizedStatement, error)
	validate func(tabula.Session[S], *compiledShape, tabula.CallMethod, []Binding) error
}

// BoundWritePlan executes a registered write on one session.
type BoundWritePlan[S any] struct {
	plan    *WritePlan[S]
	s       tabula.Session[S]
	bindErr error
	run     func(context.Context, tabula.AuthorizedStatement) (int64, error)
}

func bindWritePlan[T, S any](plan *WritePlan[S], session tabula.Session[S], execution rowExecution[T, S]) *BoundWritePlan[S] {
	b := &BoundWritePlan[S]{plan: plan, s: session, bindErr: execution.bindErr}
	b.run = func(ctx context.Context, call tabula.AuthorizedStatement) (int64, error) {
		return execution.run(ctx, "write", call, func(ctx context.Context) (int64, error) {
			return execution.driver.ExecAuthorized(ctx, call)
		})
	}
	return b
}

// Bind attaches the write to a session from the declaring registry.
func (p *WritePlan[S]) Bind(session tabula.Session[S]) *BoundWritePlan[S] {
	if p == nil || p.bind == nil {
		return &BoundWritePlan[S]{bindErr: tabula.ErrStatementAuthority}
	}
	return p.bind(session)
}

func writeChoiceForm(hasSets bool, set string) (string, error) {
	if hasSets {
		if set == "" {
			return "", tabula.ErrOperationDenied
		}
		return "set." + set, nil
	}
	if set != "" {
		return "", tabula.ErrOperationDenied
	}
	return "write", nil
}

// Exec executes a fixed write statement and reports the outer command's
// affected count. Declared batches use ExecBatch; named set families use ExecFor.
func (b *BoundWritePlan[S]) Exec(ctx context.Context, values ...Binding) (int64, error) {
	return b.ExecFor(ctx, WriteChoice{}, values...)
}

// ExecFor executes a write selecting a named assignment set and/or optional
// WHERE filters. Reports the outer command's affected row count.
func (b *BoundWritePlan[S]) ExecFor(ctx context.Context, choice WriteChoice, values ...Binding) (int64, error) {
	if b == nil || b.plan == nil {
		return 0, tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return 0, b.bindErr
	}
	if b.plan.batch != nil {
		return 0, tabula.ErrOperationDenied
	}
	form, err := writeChoiceForm(b.plan.hasSets, choice.Set)
	if err != nil {
		return 0, err
	}
	shape, err := b.plan.family.variant(b.s.Unscoped(), choice.Filters, form)
	if err != nil {
		return 0, err
	}
	return b.execute(ctx, shape, writeBindings(shape, values, b.plan.family.live))
}

func (b *BoundWritePlan[S]) execute(ctx context.Context, shape *compiledShape, values []Binding) (int64, error) {
	call, err := b.plan.bindCall(b.s, shape, tabula.CallExec, values)
	if err != nil {
		return 0, err
	}
	return b.run(ctx, call)
}

// ExecBatch validates every original row before I/O, chooses only declared
// row-count forms, and rolls all chunks back on any execution failure. Values
// supplies common inputs outside the VALUES template, such as conflict inputs.
// An empty batch performs no I/O and does not require OperationSession.
func (b *BoundWritePlan[S]) ExecBatch(ctx context.Context, rows [][]Binding, values ...Binding) (int64, error) {
	if b == nil || b.plan == nil {
		return 0, tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return 0, b.bindErr
	}
	if b.plan.batch == nil {
		return 0, tabula.ErrOperationDenied
	}
	chunks, err := b.plan.batch.prepare(b.plan.family, b.s.Unscoped(), rows, values)
	if err != nil {
		return 0, err
	}
	for _, chunk := range chunks {
		if err := b.plan.validate(b.s, chunk.shape, tabula.CallExec, chunk.values); err != nil {
			return 0, err
		}
	}
	if len(chunks) == 0 {
		return 0, nil
	}
	operation, ok := b.s.(tabula.OperationSession[S])
	if !ok {
		return 0, tabula.ErrOperationRequired
	}
	var total int64
	err = operation.WithinOperation(ctx, func(ctx context.Context, child tabula.Session[S]) error {
		bound := b.plan.Bind(child)
		if bound.bindErr != nil {
			return bound.bindErr
		}
		for _, chunk := range chunks {
			count, err := bound.execute(ctx, chunk.shape, chunk.values)
			if err != nil {
				return err
			}
			total += count
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// --- ReturningPlan & BoundReturningPlan ---

// ReturningPlan owns a complete write and its ordered result decoder. It
// offers All, Iter, AllFor, IterFor, and AllBatch without rewriting the
// mutation with a read-style LIMIT.
type ReturningPlan[T, S any] struct {
	owner   *descriptor[T, S]
	indexes []int
	family  *rowFamily
	batch   *writeBatch
	hasSets bool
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

func (b *BoundReturningPlan[T, S]) prepare(choice WriteChoice, values []Binding) (writeChunk, error) {
	if b == nil || b.plan == nil {
		return writeChunk{}, tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return writeChunk{}, b.bindErr
	}
	if b.plan.batch != nil {
		return writeChunk{}, tabula.ErrOperationDenied
	}
	form, err := writeChoiceForm(b.plan.hasSets, choice.Set)
	if err != nil {
		return writeChunk{}, err
	}
	shape, err := b.family.variant(b.s.Unscoped(), choice.Filters, form)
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
	return b.AllFor(ctx, WriteChoice{}, values...)
}

// AllFor executes the selected set/filter write and returns all decoded rows.
func (b *BoundReturningPlan[T, S]) AllFor(ctx context.Context, choice WriteChoice, values ...Binding) ([]T, error) {
	chunk, err := b.prepare(choice, values)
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

// Iter streams the write result. Early break stops decoding and yielding,
// then drains the statement to observe completion or failure.
func (b *BoundReturningPlan[T, S]) Iter(ctx context.Context, values ...Binding) iter.Seq2[T, error] {
	return b.IterFor(ctx, WriteChoice{}, values...)
}

// IterFor streams the selected set/filter write result with operation cleanup.
func (b *BoundReturningPlan[T, S]) IterFor(ctx context.Context, choice WriteChoice, values ...Binding) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		chunk, err := b.prepare(choice, values)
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

// --- Batch & Binding Helpers ---

func writeBindings(shape *compiledShape, values, private []Binding) []Binding {
	out := slices.Clone(values)
	for _, value := range private {
		if _, used := shape.layout.positions[value.input]; used {
			out = append(out, value)
		}
	}
	return out
}

func validateWriteBindings[T, S any](owner *descriptor[T, S], session tabula.Session[S], shape *compiledShape, method tabula.CallMethod, values []Binding) error {
	if owner == nil || shape == nil || shape.compiled == nil || shape.layout == nil {
		return tabula.ErrStatementAuthority
	}
	if err := owner.ValidateAuth(session, shape.compiled, uint8(method), shape.layout.scoped); err != nil {
		return err
	}
	_, err := shape.layout.bind(nil, values)
	return err
}

type writeBatch struct {
	sizes   []int
	aliases map[int][]map[*typedInput]*typedInput
}

type writeChunk struct {
	shape  *compiledShape
	values []Binding
}

func writeForms(node writeDeclaration) (map[string]statementNode, *writeBatch, bool, error) {
	if len(node.sets) != 0 {
		if node.command != "UPDATE" || len(node.set) != 0 || len(node.batch) != 0 {
			return nil, nil, false, fmt.Errorf("tabula: Sets requires an UPDATE without Set or Batch")
		}
		forms := make(map[string]statementNode, len(node.sets))
		for _, set := range node.sets {
			if !rowLabel(set.Name) || len(set.Assignments) == 0 || forms["set."+set.Name] != nil {
				return nil, nil, false, fmt.Errorf("tabula: invalid or duplicate assignment set %q", set.Name)
			}
			n := node
			n.set = slices.Clone(set.Assignments)
			n.sets, n.optional = nil, nil
			forms["set."+set.Name] = n
		}
		return forms, nil, true, nil
	}
	if len(node.batch) == 0 {
		node.optional = nil
		return map[string]statementNode{"write": node}, nil, false, nil
	}
	if node.command != "INSERT" || len(node.rows) != 1 || node.defaults || node.selection != nil || len(node.tables) != 0 {
		return nil, nil, false, fmt.Errorf("tabula: Batch requires one VALUES template without modifying common tables")
	}
	batch := &writeBatch{sizes: slices.Clone(node.batch), aliases: make(map[int][]map[*typedInput]*typedInput)}
	slices.Sort(batch.sizes)
	if batch.sizes[0] != 1 {
		return nil, nil, false, fmt.Errorf("tabula: Batch must include size 1 for remainders")
	}
	forms := make(map[string]statementNode)
	for _, size := range batch.sizes {
		if size < 1 || size > 65535 || batch.aliases[size] != nil {
			return nil, nil, false, fmt.Errorf("tabula: invalid or duplicate Batch row count")
		}
		n := node
		n.rows = make([][]RowAssignment, size)
		n.aliases = make([]map[*typedInput]*typedInput, size)
		for i := range size {
			n.rows[i] = node.rows[0]
			n.aliases[i] = make(map[*typedInput]*typedInput)
		}
		batch.aliases[size] = n.aliases
		forms[batchForm(size)] = n
	}
	slices.Reverse(batch.sizes)
	return forms, batch, false, nil
}

func batchForm(size int) string { return "rows." + strconv.Itoa(size) }

func (batch *writeBatch) prepare(family *rowFamily, unscoped bool, rows [][]Binding, common []Binding) ([]writeChunk, error) {
	var chunks []writeChunk
	for offset := 0; offset < len(rows); {
		size := 1
		for _, candidate := range batch.sizes {
			if candidate <= len(rows)-offset {
				size = candidate
				break
			}
		}
		shape, err := family.variant(unscoped, nil, batchForm(size))
		if err != nil {
			return nil, err
		}
		values := slices.Clone(common)
		for i, row := range rows[offset : offset+size] {
			aliases := batch.aliases[size][i]
			seen := make(map[*typedInput]bool)
			for _, value := range row {
				alias := aliases[value.input]
				if alias == nil || seen[value.input] {
					return nil, fmt.Errorf("tabula: batch row %d has an unknown or duplicate binding", offset+i+1)
				}
				seen[value.input] = true
				if value.err != nil {
					return nil, fmt.Errorf("tabula: encode batch row %d: %w", offset+i+1, value.err)
				}
				value.input = alias
				values = append(values, value)
			}
			if len(seen) != len(aliases) {
				return nil, fmt.Errorf("tabula: batch row %d is missing bindings", offset+i+1)
			}
		}
		chunks = append(chunks, writeChunk{shape, writeBindings(shape, values, family.live)})
		offset += size
	}
	return chunks, nil
}
