package plan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
)

// FrameMode selects the native window-frame unit.
type FrameMode uint8

const (
	FrameRows FrameMode = iota + 1
	FrameRange
	FrameGroups
)

// FrameExclusion removes rows from the frame after determining its bounds.
type FrameExclusion uint8

const (
	ExcludeNoOthers FrameExclusion = iota
	ExcludeCurrentRow
	ExcludeGroup
	ExcludeTies
)

// WindowFrame declares an explicit BETWEEN frame.
type WindowFrame struct {
	Mode    FrameMode
	Start   FrameBound
	End     FrameBound
	Exclude FrameExclusion
}

// FrameBound is a sealed window-frame endpoint.
type FrameBound struct {
	kind  uint8
	value scalarOperand
}

const (
	boundUnboundedPreceding uint8 = iota + 1
	boundPreceding
	boundCurrent
	boundFollowing
	boundUnboundedFollowing
)

// UnboundedPreceding starts at the first partition row.
func UnboundedPreceding() FrameBound { return FrameBound{kind: boundUnboundedPreceding} }

// Preceding declares a typed nonnegative frame distance before the current row.
func Preceding[V any](offset Expr[V]) FrameBound {
	return FrameBound{kind: boundPreceding, value: offset.scalarOperand()}
}

// CurrentRow selects the current row, or its peer boundary for RANGE/GROUPS.
func CurrentRow() FrameBound { return FrameBound{kind: boundCurrent} }

// Following declares a typed nonnegative frame distance after the current row.
func Following[V any](offset Expr[V]) FrameBound {
	return FrameBound{kind: boundFollowing, value: offset.scalarOperand()}
}

// UnboundedFollowing ends at the last partition row.
func UnboundedFollowing() FrameBound { return FrameBound{kind: boundUnboundedFollowing} }

// WholePartition explicitly includes every row of the partition.
func WholePartition() WindowFrame {
	return WindowFrame{Mode: FrameRows, Start: UnboundedPreceding(), End: UnboundedFollowing()}
}

// RunningRows includes the partition's rows through the current ordered row.
func RunningRows() WindowFrame {
	return WindowFrame{Mode: FrameRows, Start: UnboundedPreceding(), End: CurrentRow()}
}

func (f WindowFrame) identity() string {
	return fmt.Sprintf("/frame/%d/%d/%d/%d", f.Mode, f.Start.kind, f.End.kind, f.Exclude)
}

func (f WindowFrame) validate(order []RowTerm) error {
	if f.Mode == 0 {
		if f.Start.kind != 0 || f.End.kind != 0 || f.Exclude != 0 {
			return fmt.Errorf("tabula: frame bounds and exclusions require a frame mode")
		}
		return nil
	}
	if f.Mode > FrameGroups || f.Exclude > ExcludeTies || f.Start.kind < boundUnboundedPreceding || f.Start.kind >= boundUnboundedFollowing || f.End.kind < boundPreceding || f.End.kind > boundUnboundedFollowing || f.End.kind < f.Start.kind {
		return fmt.Errorf("tabula: invalid window frame mode, exclusion or bound ordering")
	}
	if f.Mode == FrameGroups && len(order) == 0 {
		return fmt.Errorf("tabula: GROUPS frame requires ORDER BY")
	}
	for _, bound := range []FrameBound{f.Start, f.End} {
		if bound.kind != boundPreceding && bound.kind != boundFollowing {
			continue
		}
		v := bound.value
		if v.part == nil || v.kind.GoType == nil {
			return fmt.Errorf("tabula: frame offset requires a declared expression")
		}
		if err := walkExpr(v.part, func(p expressionPart, _ expressionTraits) error {
			switch p.(type) {
			case *typedInput, scalarNode, comparison, rowNull, rowBoolTest, rowNot, rowOr, conjunction:
				return nil
			default:
				return fmt.Errorf("tabula: frame offset cannot contain a row, query, aggregate or window")
			}
		}); err != nil {
			return err
		}
		if f.Mode != FrameRange {
			if !nativeType(v.kind, "int8") {
				return fmt.Errorf("tabula: ROWS and GROUPS offsets require exact int8")
			}
		} else if len(order) != 1 || windowRangeSignature(order[0].orderValue().kind, v.kind) == "" {
			return fmt.Errorf("tabula: RANGE offset requires one reviewed native order/offset pair")
		}
	}
	return nil
}

func windowRangeSignature(order, offset catalogType) string {
	if order.Schema != "pg_catalog" || offset.Schema != "pg_catalog" || order.Element != nil || offset.Element != nil {
		return ""
	}
	valid := false
	switch order.Name {
	case "int2", "int4":
		valid = nativeType(offset, "int2", "int4", "int8")
	case "int8", "numeric", "float8", "interval":
		valid = sameSQLType(order, offset)
	case "float4":
		valid = nativeType(offset, "float8")
	case "date", "timestamp", "timestamptz", "time", "timetz":
		valid = nativeType(offset, "interval")
	}
	if !valid {
		return ""
	}
	return "pg_catalog.in_range(" + order.Name + "," + order.Name + "," + offset.Name + ",boolean,boolean)"
}

func (f WindowFrame) render(c *typedCompiler, order []RowTerm) (string, error) {
	if err := f.validate(order); err != nil || f.Mode == 0 {
		return "", err
	}
	parts := make([]string, 2)
	for i, bound := range []FrameBound{f.Start, f.End} {
		switch bound.kind {
		case boundUnboundedPreceding:
			parts[i] = "UNBOUNDED PRECEDING"
		case boundUnboundedFollowing:
			parts[i] = "UNBOUNDED FOLLOWING"
		case boundCurrent:
			parts[i] = "CURRENT ROW"
		default:
			value, err := bound.value.part.render(c)
			if err != nil {
				return "", err
			}
			if f.Mode == FrameRange {
				c.requireNative(windowRangeSignature(order[0].orderValue().kind, bound.value.kind))
			}
			parts[i] = value + " PRECEDING"
			if bound.kind == boundFollowing {
				parts[i] = value + " FOLLOWING"
			}
		}
	}
	mode := [...]string{"", "ROWS", "RANGE", "GROUPS"}[f.Mode]
	exclusion := [...]string{"", " EXCLUDE CURRENT ROW", " EXCLUDE GROUP", " EXCLUDE TIES"}[f.Exclude]
	return mode + " BETWEEN " + strings.Join(parts, " AND ") + exclusion, nil
}

// WindowSpec declares partitioning, peer order and an optional frame.
type WindowSpec struct {
	Name      string
	Partition []Scalar
	Order     []RowTerm
	Frame     WindowFrame
}

// RowNumber numbers rows from one within each partition.
func RowNumber() Expr[int64] { return newWindowFunction("row_number", Int8()) }

// Rank ranks peer groups with gaps, starting at one.
func Rank() Expr[int64] { return newWindowFunction("rank", Int8()) }

// DenseRank ranks peer groups without gaps, starting at one.
func DenseRank() Expr[int64] { return newWindowFunction("dense_rank", Int8()) }

// PercentRank returns (rank-1)/(partition size-1), or zero for a singleton.
func PercentRank() Expr[float64] {
	return newWindowFunction("percent_rank", tabula.CatalogType[float64]("pg_catalog", "float8", nil))
}

// CumeDist returns the fraction of partition rows preceding or peer to a row.
func CumeDist() Expr[float64] {
	return newWindowFunction("cume_dist", tabula.CatalogType[float64]("pg_catalog", "float8", nil))
}

// NTile divides the partition into the supplied positive int4 bucket count.
func NTile(buckets Expr[int32]) Expr[int32] {
	return newWindowFunction("ntile", Int4(), buckets.scalarOperand())
}

// Lag reads value at the explicit int4 offset before this row, or fallback.
func Lag[V any](value Expr[V], offset Expr[int32], fallback Expr[V]) Expr[V] {
	return newWindowFunction("lag", value.kind, scalarArgs(value, offset, fallback)...)
}

// Lead reads value at the explicit int4 offset after this row, or fallback.
func Lead[V any](value Expr[V], offset Expr[int32], fallback Expr[V]) Expr[V] {
	return newWindowFunction("lead", value.kind, scalarArgs(value, offset, fallback)...)
}

// FirstValue reads the first frame row, or NULL for an empty frame.
func FirstValue[V any](value Expr[V]) Expr[V] {
	return newWindowFunction("first_value", value.kind, value.scalarOperand())
}

// LastValue reads the last frame row, or NULL for an empty frame.
func LastValue[V any](value Expr[V]) Expr[V] {
	return newWindowFunction("last_value", value.kind, value.scalarOperand())
}

// NthValue reads the one-based int4 position in the frame, or NULL if absent.
func NthValue[V any](value Expr[V], position Expr[int32]) Expr[V] {
	return newWindowFunction("nth_value", value.kind, scalarArgs(value, position)...)
}

type windowFunction struct {
	name   string
	result catalogType
	args   []scalarOperand
}

func newWindowFunction[V any](name string, kind tabula.PGType[V], args ...scalarOperand) Expr[V] {
	n := windowFunction{name: name, result: typeID(kind), args: args}
	return Expr[V]{part: n, kind: kind, nullable: n.nullableAfterJoin(nil)}
}

func (n windowFunction) expressionTraits() expressionTraits {
	t := expressionTraits{identity: "window-function/" + n.name + "/" + n.result.Qualified(), window: true}
	for _, arg := range n.args {
		t.children = append(t.children, arg.part)
		t.identity += "/" + arg.kind.Qualified()
	}
	return t
}

func (n windowFunction) nullableAfterJoin(outer map[*occurrence]bool) bool {
	switch n.name {
	case "row_number", "rank", "dense_rank", "percent_rank", "cume_dist":
		return false
	case "ntile", "lag", "lead":
		return slices.ContainsFunc(n.args, func(arg scalarOperand) bool { return arg.nullableWith(outer) })
	default:
		return true
	}
}

func (windowFunction) render(*typedCompiler) (string, error) {
	return "", fmt.Errorf("tabula: window function requires Over")
}

func (n windowFunction) renderOver(c *typedCompiler) (string, error) {
	if n.result.GoType == nil {
		return "", fmt.Errorf("tabula: window function requires a declared result type")
	}
	signature := "pg_catalog." + n.name + "()"
	switch n.name {
	case "ntile":
		if !nativeType(n.args[0].kind, "int4") {
			return "", fmt.Errorf("tabula: ntile requires int4 buckets")
		}
		signature = "pg_catalog.ntile(integer)"
	case "lag", "lead":
		if !nativeType(n.args[1].kind, "int4") || !sameSQLType(n.args[0].kind, n.args[2].kind) || n.args[0].kind.GoType != n.args[2].kind.GoType {
			return "", fmt.Errorf("tabula: %s requires an int4 offset and an exactly matching default", n.name)
		}
		signature = "pg_catalog." + n.name + "(anycompatible,integer,anycompatible)"
	case "first_value", "last_value":
		signature = "pg_catalog." + n.name + "(anyelement)"
	case "nth_value":
		if !nativeType(n.args[1].kind, "int4") {
			return "", fmt.Errorf("tabula: nth_value requires an int4 position")
		}
		signature = "pg_catalog.nth_value(anyelement,integer)"
	}
	parts := make([]string, len(n.args))
	for i, arg := range n.args {
		if arg.part == nil || arg.kind.GoType == nil {
			return "", fmt.Errorf("tabula: %s requires declared arguments", n.name)
		}
		var err error
		parts[i], err = arg.part.render(c)
		if err != nil {
			return "", err
		}
	}
	c.requireNative(signature)
	return "pg_catalog." + n.name + "(" + strings.Join(parts, ", ") + ")", nil
}

// Over applies a window to a ranking/value function or an ordinary aggregate.
func Over[V any](function Expr[V], spec WindowSpec) Expr[V] {
	spec.Partition = slices.Clone(spec.Partition)
	spec.Order = slices.Clone(spec.Order)
	n := windowExpression{function: function.part, spec: spec}
	function.part = n
	function.nullable = n.nullableAfterJoin(nil)
	return function
}

type windowExpression struct {
	function expressionPart
	spec     WindowSpec
}

func (n windowExpression) expressionTraits() expressionTraits {
	f, _ := expressionStructure(n.function)
	t := expressionTraits{identity: "over/" + f.identity + "/" + n.spec.Name, children: slices.Clone(f.children), window: true, stability: f.stability}
	if a, ok := n.function.(aggregateCall); ok && (a.fn == "array_agg" || a.fn == "string_agg") && len(n.spec.Order) > 0 {
		t.stability = expressionImmutable
	}
	if n.spec.Frame.Mode == FrameRange && len(n.spec.Order) == 1 && nativeType(n.spec.Order[0].orderValue().kind, "timestamptz") &&
		(n.spec.Frame.Start.value.part != nil || n.spec.Frame.End.value.part != nil) {
		t.stability = expressionStable
	}
	for _, p := range scalarArgs(n.spec.Partition...) {
		t.children = append(t.children, p.part)
		t.identity += "/partition/" + p.kind.Qualified()
	}
	for _, term := range n.spec.Order {
		t.children = append(t.children, term.orderValue().part)
		t.identity += fmt.Sprintf("/order/%t/%t", term.desc, term.nullsFirst())
	}
	t.identity += n.spec.Frame.identity()
	for _, bound := range []FrameBound{n.spec.Frame.Start, n.spec.Frame.End} {
		if bound.value.part != nil {
			t.children = append(t.children, bound.value.part)
		}
	}
	return t
}

func (n windowExpression) nullableAfterJoin(outer map[*occurrence]bool) bool {
	if f, ok := n.function.(describedExpression); ok {
		return f.nullableAfterJoin(outer)
	}
	return true
}

func (n windowExpression) validate(outer map[*occurrence]bool) error {
	switch f := n.function.(type) {
	case windowFunction:
	case aggregateCall:
		if err := f.validatePhase(outer, true); err != nil {
			return err
		}
	default:
		return fmt.Errorf("tabula: Over requires a window function or ordinary aggregate")
	}
	if err := checkResultExpr(n, func(expressionPart) error { return nil }); err != nil {
		return err
	}
	for _, part := range scalarArgs(n.spec.Partition...) {
		if part.part == nil || !groupOrderComparable(part) {
			return fmt.Errorf("tabula: window partition requires a comparable expression")
		}
	}
	for _, term := range n.spec.Order {
		if !groupOrderComparable(term.orderValue()) {
			return fmt.Errorf("tabula: window ordering requires a comparable expression")
		}
	}
	return n.spec.Frame.validate(n.spec.Order)
}

func (n windowExpression) render(c *typedCompiler) (string, error) {
	if err := n.validate(nil); err != nil {
		return "", err
	}
	var function string
	var err error
	switch f := n.function.(type) {
	case windowFunction:
		function, err = f.renderOver(c)
	case aggregateCall:
		function, err = f.renderCall(c, true)
	default:
		return "", fmt.Errorf("tabula: Over requires a window function or ordinary aggregate")
	}
	if err != nil {
		return "", err
	}
	if n.spec.Name != "" {
		if !typedIdent(n.spec.Name) {
			return "", fmt.Errorf("tabula: invalid window name")
		}
		return function + " OVER " + typedQuote(n.spec.Name), nil
	}
	spec, err := n.spec.render(c)
	return function + " OVER (" + spec + ")", err
}

func (spec WindowSpec) render(c *typedCompiler) (string, error) {
	var clauses []string
	if len(spec.Partition) > 0 {
		parts := make([]string, len(spec.Partition))
		for i, arg := range scalarArgs(spec.Partition...) {
			if arg.part == nil {
				return "", fmt.Errorf("tabula: undeclared window partition")
			}
			var err error
			parts[i], err = arg.part.render(c)
			if err != nil {
				return "", err
			}
		}
		clauses = append(clauses, "PARTITION BY "+strings.Join(parts, ", "))
	}
	if len(spec.Order) > 0 {
		order, err := (&rowOrdering{terms: spec.Order}).orderSQL(c)
		if err != nil {
			return "", err
		}
		clauses = append(clauses, strings.TrimPrefix(order, " "))
	}
	frame, err := spec.Frame.render(c, spec.Order)
	if err != nil {
		return "", err
	}
	if frame != "" {
		clauses = append(clauses, frame)
	}
	return strings.Join(clauses, " "), nil
}

func (q ReadSelect) hasWindows() bool {
	return slices.ContainsFunc(q.project, func(p Projection) bool { return hasWindow(p.part) }) ||
		slices.ContainsFunc(q.order, func(term RowTerm) bool { return hasWindow(term.orderValue().part) })
}

func (q ReadSelect) windowClause(c *typedCompiler) (string, error) {
	var ordered []WindowSpec
	seen := make(map[string]windowExpression)
	visit := func(p expressionPart, _ expressionTraits) error {
		if n, ok := p.(windowExpression); ok && n.spec.Name != "" {
			if !typedIdent(n.spec.Name) {
				return fmt.Errorf("tabula: invalid window name")
			}
			n.function = RowNumber().part
			if prior, exists := seen[n.spec.Name]; exists {
				if !sameExpression(prior, n) {
					return fmt.Errorf("tabula: conflicting named window %q", n.spec.Name)
				}
			} else {
				seen[n.spec.Name] = n
				ordered = append(ordered, n.spec)
			}
		}
		return nil
	}
	for _, project := range q.project {
		if err := walkExpr(project.part, visit); err != nil {
			return "", err
		}
	}
	for _, term := range q.order {
		if err := walkExpr(term.orderValue().part, visit); err != nil {
			return "", err
		}
	}
	if len(ordered) == 0 {
		return "", nil
	}
	parts := make([]string, len(ordered))
	for i, spec := range ordered {
		body, err := spec.render(c)
		if err != nil {
			return "", err
		}
		parts[i] = typedQuote(spec.Name) + " AS (" + body + ")"
	}
	return " WINDOW " + strings.Join(parts, ", "), nil
}

func queryWindowNullable(n windowExpression, block *queryBlock) bool {
	switch function := n.function.(type) {
	case windowFunction:
		function.args = slices.Clone(function.args)
		for i, arg := range function.args {
			function.args[i].nullable = queryNullable(arg.part, arg.nullable, block)
		}
		return function.nullableAfterJoin(block.outerPhysical)
	case aggregateCall:
		return function.nullableAfterJoin(block.outerPhysical)
	}
	return true
}
