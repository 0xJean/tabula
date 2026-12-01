package plan

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/0xJean/tabula"
)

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

// Exec executes the one declared statement and reports the outer command's
// affected count. A declared batch uses ExecBatch instead.
func (b *BoundWritePlan[S]) Exec(ctx context.Context, values ...Binding) (int64, error) {
	if b == nil || b.plan == nil {
		return 0, tabula.ErrStatementAuthority
	}
	if b.bindErr != nil {
		return 0, b.bindErr
	}
	if b.plan.batch != nil {
		return 0, tabula.ErrOperationDenied
	}
	shape, err := b.plan.family.variant(b.s.Unscoped(), nil, "write")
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

func writeBindings(shape *compiledShape, values, private []Binding) []Binding {
	out := slices.Clone(values)
	for _, value := range private {
		if _, used := shape.layout.positions[value.input]; used {
			out = append(out, value)
		}
	}
	return out
}

// Validate the original bindings before opening a savepoint. Driver adaptation
// occurs only when binding the actual call for the operation's sealed child.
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

type writeBatch struct {
	sizes   []int
	aliases map[int][]map[*typedInput]*typedInput
}

type writeChunk struct {
	shape  *compiledShape
	values []Binding
}

func writeForms(node writeDeclaration) (map[string]statementNode, *writeBatch, error) {
	if len(node.batch) == 0 {
		return map[string]statementNode{"write": node}, nil, nil
	}
	if node.command != "INSERT" || len(node.rows) != 1 || node.defaults || node.selection != nil || len(node.tables) != 0 {
		return nil, nil, fmt.Errorf("tabula: Batch requires one VALUES template without modifying common tables")
	}
	batch := &writeBatch{sizes: slices.Clone(node.batch), aliases: make(map[int][]map[*typedInput]*typedInput)}
	slices.Sort(batch.sizes)
	if batch.sizes[0] != 1 {
		return nil, nil, fmt.Errorf("tabula: Batch must include size 1 for remainders")
	}
	forms := make(map[string]statementNode)
	for _, size := range batch.sizes {
		if size < 1 || size > 65535 || batch.aliases[size] != nil {
			return nil, nil, fmt.Errorf("tabula: invalid or duplicate Batch row count")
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
	return forms, batch, nil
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
