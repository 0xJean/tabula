package plan

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/0xJean/tabula"
)

// Expr is a typed expression assembled from descriptor fields and inputs.
type Expr[V any] struct {
	part     expressionPart
	kind     tabula.PGType[V]
	nullable bool
}

// Pred is an Expr[bool] and can be passed directly to Project. A nullable
// predicate projects SQL UNKNOWN as NULL and follows three-valued logic in WHERE.
type Pred = Expr[bool]

// Scalar is a declared typed expression in a heterogeneous argument list.
// Its PostgreSQL type, input codec and relation identity stay attached to it.
type Scalar interface {
	scalarOperand() scalarOperand
}

type scalarOperand struct {
	part     expressionPart
	kind     catalogType
	nullable bool
}

func (e Expr[V]) scalarOperand() scalarOperand {
	return scalarOperand{e.part, typeID(e.kind), e.nullable}
}

func (v scalarOperand) nullableWith(outer map[*occurrence]bool) bool {
	return v.nullable || nullExtended(v.part, outer)
}

type expressionPart interface {
	render(*typedCompiler) (string, error)
}

// expressionTraits describes SQL structure independently of a renderer's slot
// numbering. identity includes the closed overload, type and grammar options.
type expressionTraits struct {
	identity  string
	children  []expressionPart
	stability expressionStability
	aggregate bool
	window    bool
}

type expressionStability uint8

const (
	expressionImmutable expressionStability = iota
	expressionStable
	expressionVolatile
)

type describedExpression interface {
	expressionPart
	expressionTraits() expressionTraits
	nullableAfterJoin(map[*occurrence]bool) bool
}

// expressionStructure covers every AST node so walkers share one traversal.
func expressionStructure(p expressionPart) (expressionTraits, bool) {
	var t expressionTraits
	switch n := p.(type) {
	case describedExpression:
		return n.expressionTraits(), true
	case *fieldRef:
		return expressionTraits{identity: "field"}, n != nil && n.source != nil
	case *typedInput:
		return expressionTraits{identity: "slot"}, n != nil
	case comparison:
		t.identity, t.children = n.op, []expressionPart{n.left, n.right}
	case membership:
		t.identity = "in"
		if n.array {
			t.identity = "any"
		}
		t.children = append([]expressionPart{n.value}, n.members...)
	case rowNull:
		t.identity = "is null"
		if n.not {
			t.identity = "is not null"
		}
		t.children = []expressionPart{n.value}
	case rowBoolTest:
		t.identity, t.children = n.op, []expressionPart{n.value}
	case rowNot:
		t.identity, t.children = "not", []expressionPart{n.term.part}
	case conjunction:
		t.identity, t.children = "and", predicateParts(n)
	case rowOr:
		t.identity, t.children = "or", predicateParts(n)
	default:
		return t, false
	}
	return t, true
}

func predicateParts(terms []Pred) []expressionPart {
	parts := make([]expressionPart, len(terms))
	for i, term := range terms {
		parts[i] = term.part
	}
	return parts
}

// walkExpr visits p and every structural child in pre-order. Returning a
// non-nil error stops traversal immediately.
func walkExpr(p expressionPart, fn func(expressionPart, expressionTraits) error) error {
	traits, ok := expressionStructure(p)
	if !ok {
		return fmt.Errorf("tabula: unsupported or undeclared row expression")
	}
	if err := fn(p, traits); err != nil {
		return err
	}
	for _, child := range traits.children {
		if err := walkExpr(child, fn); err != nil {
			return err
		}
	}
	return nil
}

// anyExpr reports whether fn matches p or any structural descendant.
func anyExpr(p expressionPart, fn func(expressionPart, expressionTraits) bool) bool {
	traits, ok := expressionStructure(p)
	if !ok {
		return false
	}
	if fn(p, traits) {
		return true
	}
	for _, child := range traits.children {
		if anyExpr(child, fn) {
			return true
		}
	}
	return false
}

func sameExpression(a, b expressionPart) bool {
	switch left := a.(type) {
	case queryResultRef:
		right, ok := b.(queryResultRef)
		return ok && left.source == right.source && left.id == right.id
	case queryExpression:
		return false // Independent queries are not an expression equality proof.
	case *fieldRef:
		right, ok := b.(*fieldRef)
		return ok && left != nil && right != nil && left.source == right.source &&
			left.name == right.name && sameSQLType(left.kind, right.kind)
	case *typedInput:
		right, ok := b.(*typedInput)
		return ok && left != nil && left == right
	}
	left, ok := expressionStructure(a)
	if !ok {
		return false
	}
	right, ok := expressionStructure(b)
	return ok && left.identity == right.identity && left.aggregate == right.aggregate && left.window == right.window &&
		slices.EqualFunc(left.children, right.children, sameExpression)
}

// repeatableExpression excludes clocks, session-dependent operations and
// volatile calls at any depth in an ordering or result-key proof.
func repeatableExpression(p expressionPart) bool {
	return walkExpr(p, func(_ expressionPart, t expressionTraits) error {
		if t.stability != expressionImmutable {
			return errNotRepeatable
		}
		return nil
	}) == nil
}

var errNotRepeatable = fmt.Errorf("not repeatable")

func expressionHasVolatile(part expressionPart) bool {
	return walkExpr(part, func(_ expressionPart, t expressionTraits) error {
		if t.stability == expressionVolatile {
			return errNotRepeatable
		}
		return nil
	}) != nil
}

func hasAggregate(p expressionPart) bool {
	return anyExpr(p, func(_ expressionPart, t expressionTraits) bool { return t.aggregate })
}

func hasWindow(p expressionPart) bool {
	return anyExpr(p, func(_ expressionPart, t expressionTraits) bool { return t.window })
}

type typedCompiler struct {
	queryReads     map[physicalName]bool
	queryShapes    []tabula.StatementShape
	block          *queryBlock
	inputPrefix    string
	inputAliases   map[*typedInput]*typedInput
	querySerial    int
	sources        map[*occurrence]bool // true after rendering the occurrence's scope predicate
	from           []*occurrence
	params         *parameterLayout
	reads          map[physicalColumn]catalogType
	selectCols     map[physicalName]map[string]bool
	hasSecret      bool
	scopeType      catalogType
	functions      map[string]bool
	conflictTarget *occurrence
}

// requireNative records the exact pg_proc identity selected by a closed
// expression overload, including polymorphic identities when applicable.
func (c *typedCompiler) requireNative(signature string) {
	if c.functions == nil {
		c.functions = make(map[string]bool)
	}
	c.functions[signature] = true
}

func newQueryCompiler(scoped bool, issuer *statementIssuer, sources []rowSource) (*typedCompiler, error) {
	c := &typedCompiler{
		queryReads: make(map[physicalName]bool),
		sources:    make(map[*occurrence]bool),
		reads:      make(map[physicalColumn]catalogType),
		selectCols: make(map[physicalName]map[string]bool),
		params:     newParameterLayout(false),
	}
	for _, src := range sources {
		if src.rel == nil || src.rel.entry == nil || src.rel.issuer == nil || (issuer != nil && src.rel.issuer != issuer) {
			return nil, fmt.Errorf("tabula: query sources must belong to one registry")
		}
		if _, ok := c.sources[src.rel]; ok {
			continue
		}
		c.sources[src.rel] = false
		c.from = append(c.from, src.rel)
		if c.selectCols[src.rel.table] == nil {
			c.selectCols[src.rel.table] = make(map[string]bool)
		}
		c.params.scoped = c.params.scoped || scoped && src.rel.scope == tabula.ByScopeColumn()
	}
	return c, nil
}

func (c *typedCompiler) queryAlias() string {
	alias := "_tabula_" + strconv.Itoa(c.querySerial)
	c.querySerial++
	return alias
}

// scopePredicate emits only the declared occurrence's scope condition. A
// database-enforced or global relation never reserves a session parameter.
func (c *typedCompiler) scopePredicate(src *occurrence, kind catalogType) (string, error) {
	if _, ok := c.sources[src]; !ok {
		return "", fmt.Errorf("tabula: undeclared scope occurrence")
	}
	if !c.params.scoped || src.scope != tabula.ByScopeColumn() {
		return "", nil
	}
	if !matchesColumnType(src.scopeGoType, kind.GoType) || (c.scopeType.GoType != nil && !sameSQLType(c.scopeType, kind)) {
		return "", fmt.Errorf("tabula: incompatible PostgreSQL type for scope column on %q", src.alias)
	}
	col := physicalColumn{Table: src.table, Name: src.scopeColumn}
	if err := col.Record(c.reads, kind); err != nil {
		return "", err
	}
	c.scopeType = kind
	c.selectCols[src.table][src.scopeColumn] = true
	c.sources[src] = true
	c.hasSecret = c.hasSecret || src.scopeSecret
	alias := src.alias
	if c.block != nil && c.block.physicalAliases[src] != "" {
		alias = c.block.physicalAliases[src]
	}
	op, err := c.comparisonOperator(kind, "=")
	if err != nil {
		return "", err
	}
	return "(" + typedQuote(alias) + "." + typedQuote(src.scopeColumn) + " " + op + " " + kind.Cast("$1") + ")", nil
}

// readRequirements records each physical table once, even if two aliases
// refer to it. Ordered output makes the snapshot independent of map iteration.
func (c *typedCompiler) readRequirements() (tabula.StatementShape, error) {
	var s tabula.StatementShape
	s.Effects = tabula.EffectRead
	tables := make(map[string]physicalName)
	for _, src := range c.from {
		if c.queryReads != nil && !c.queryReads[src.table] && len(c.selectCols[src.table]) == 0 {
			continue
		}
		if err := src.checkCommand("SELECT"); err != nil {
			return tabula.StatementShape{}, err
		}
		tables[src.table.SQL()] = src.table
	}
	for _, table := range slices.Sorted(maps.Keys(tables)) {
		s.Access = append(s.Access, tabula.ShapeAccess{Relation: table, Command: "SELECT"})
		columns := slices.Sorted(maps.Keys(c.selectCols[tables[table]]))
		if len(columns) == 0 {
			s.AnyColumnSelect = append(s.AnyColumnSelect, table)
		} else {
			s.Privileges = append(s.Privileges, tabula.DefinedPrivilege{Table: table, Privilege: "SELECT", Columns: columns})
		}
	}
	return s, nil
}

// Expr references this column on its declaring occurrence.
func (f Field[V]) Expr() Expr[V] {
	if f.ref == nil {
		return Expr[V]{}
	}
	return Expr[V]{f.ref, f.kind, f.ref.nullable}
}

func (c *typedCompiler) read(f *fieldRef) error {
	if f == nil {
		return fmt.Errorf("tabula: undeclared field")
	}
	if _, ok := c.sources[f.source]; !ok {
		return fmt.Errorf("tabula: field is outside the statement's relation scope")
	}
	if c.block != nil {
		if err := c.block.resolvePhysical(f.source, 0); err != nil {
			return err
		}
	}
	column := physicalColumn{Table: f.source.table, Name: f.name}
	if err := column.Record(c.reads, f.kind); err != nil {
		return err
	}
	c.selectCols[f.source.table][f.name] = true
	c.hasSecret = c.hasSecret || f.secret
	return nil
}

func (f *fieldRef) render(c *typedCompiler) (string, error) {
	if err := c.read(f); err != nil {
		return "", err
	}
	alias := f.source.alias
	if c.block != nil && c.block.physicalAliases[f.source] != "" {
		alias = c.block.physicalAliases[f.source]
	}
	return typedQuote(alias) + "." + typedQuote(f.name), nil
}

// Expr references a bound value. Its value never enters the SQL text.
func (s Slot[V]) Expr() Expr[V] {
	if s.input == nil {
		return Expr[V]{}
	}
	return Expr[V]{part: s.input, kind: s.kind, nullable: typeNullable(s.kind)}
}

func (i *typedInput) render(c *typedCompiler) (string, error) {
	if c.inputAliases != nil && c.inputPrefix != "" && i.fixed == nil && c.inputAliases[i] == nil {
		alias := *i
		alias.name = c.inputPrefix + i.name
		c.inputAliases[i] = &alias
	}
	if alias := c.inputAliases[i]; alias != nil {
		i = alias
	}
	slot, err := c.params.parameter(i)
	if err != nil {
		return "", err
	}
	return i.kind.Cast(slot), nil
}

type comparison struct {
	op           string
	left, right  expressionPart
	matchingType bool
	kind         catalogType
}

func compareOpWord(op string) string {
	switch op {
	case "=":
		return "eq"
	case "<>":
		return "ne"
	case "<":
		return "lt"
	case "<=":
		return "le"
	case ">":
		return "gt"
	case ">=":
		return "ge"
	default:
		return ""
	}
}

func (c *typedCompiler) comparisonOperator(kind catalogType, op string) (string, error) {
	operation := compareOpWord(op)
	if operation == "" {
		return op, nil
	}
	if readComparable(kind) {
		if err := requireReadComparison(c, kind, operation); err != nil {
			return "", err
		}
	}
	return "OPERATOR(pg_catalog." + op + ")", nil
}

func (v comparison) render(c *typedCompiler) (string, error) {
	if !v.matchingType || v.left == nil || v.right == nil {
		if v.op == "LIKE" || v.op == "ILIKE" {
			return "", fmt.Errorf("tabula: %s requires declared PostgreSQL string operands", v.op)
		}
		return "", fmt.Errorf("tabula: %s requires operands of the same declared PostgreSQL type", v.op)
	}
	left, err := v.left.render(c)
	if err != nil {
		return "", err
	}
	right, err := v.right.render(c)
	if err != nil {
		return "", err
	}
	op, err := c.comparisonOperator(v.kind, v.op)
	if err != nil {
		return "", err
	}
	return "(" + left + " " + op + " " + right + ")", nil
}

func typedComparison[V any](op string, left, right Expr[V], nullable bool) Pred {
	return Pred{comparison{op, left.part, right.part, sameSQLType(typeID(left.kind), typeID(right.kind)), typeID(left.kind)}, Bool(), nullable}
}

// Eq compares two expressions of the same PostgreSQL type.
func Eq[V any](left, right Expr[V]) Pred {
	return typedComparison("=", left, right, left.nullable || right.nullable)
}

// Ne compares two expressions for inequality.
func Ne[V any](a, b Expr[V]) Pred { return typedComparison("<>", a, b, a.nullable || b.nullable) }

// Lt compares two expressions using PostgreSQL less-than semantics.
func Lt[V any](a, b Expr[V]) Pred { return typedComparison("<", a, b, a.nullable || b.nullable) }

// Le compares two expressions using PostgreSQL less-than-or-equal semantics.
func Le[V any](a, b Expr[V]) Pred { return typedComparison("<=", a, b, a.nullable || b.nullable) }

// Gt compares two expressions using PostgreSQL greater-than semantics.
func Gt[V any](a, b Expr[V]) Pred { return typedComparison(">", a, b, a.nullable || b.nullable) }

// Ge compares two expressions using PostgreSQL greater-than-or-equal semantics.
func Ge[V any](a, b Expr[V]) Pred { return typedComparison(">=", a, b, a.nullable || b.nullable) }

// IsNotDistinct compares values using PostgreSQL's null-safe equality.
func IsNotDistinct[V any](left, right Expr[V]) Pred {
	return typedComparison("IS NOT DISTINCT FROM", left, right, false)
}

// IsDistinct compares values using PostgreSQL's null-safe inequality.
func IsDistinct[V any](left, right Expr[V]) Pred {
	return typedComparison("IS DISTINCT FROM", left, right, false)
}

// Like matches a PostgreSQL string pattern.
func Like[V, P ~string](value Expr[V], pattern Expr[P]) Pred {
	return matchPattern("LIKE", value, pattern)
}

// ILike matches a string pattern case-insensitively using PostgreSQL's locale.
func ILike[V, P ~string](value Expr[V], pattern Expr[P]) Pred {
	return matchPattern("ILIKE", value, pattern)
}

func matchPattern[V, P ~string](op string, value Expr[V], pattern Expr[P]) Pred {
	isText := func(t catalogType) bool {
		return t.Schema == "pg_catalog" && (t.Name == "text" || t.Name == "varchar" || t.Name == "bpchar")
	}
	return Pred{comparison{op, value.part, pattern.part, isText(typeID(value.kind)) && isText(typeID(pattern.kind)), typeID(value.kind)}, Bool(), value.nullable || pattern.nullable}
}

type conjunction []Pred

// And combines two or more typed predicates in declaration order.
func And(first, second Pred, rest ...Pred) Pred {
	terms := slices.Concat([]Pred{first, second}, rest)
	return Pred{conjunction(terms), Bool(), slices.ContainsFunc(terms, func(p Pred) bool { return p.nullable })}
}

func (terms conjunction) render(c *typedCompiler) (string, error) {
	return renderBoolList(c, terms, " AND ")
}

type rowOr []Pred

// Or combines predicates in declaration order with SQL three-valued logic.
func Or(first, second Pred, rest ...Pred) Pred {
	terms := slices.Concat([]Pred{first, second}, rest)
	return Pred{rowOr(terms), Bool(), slices.ContainsFunc(terms, func(p Pred) bool { return p.nullable })}
}

func (terms rowOr) render(c *typedCompiler) (string, error) {
	return renderBoolList(c, terms, " OR ")
}

func renderBoolList(c *typedCompiler, terms []Pred, sep string) (string, error) {
	parts := make([]string, len(terms))
	for i, p := range terms {
		s, err := renderRowPredicate(c, p)
		if err != nil {
			return "", err
		}
		parts[i] = s
	}
	return "(" + strings.Join(parts, sep) + ")", nil
}

type rowNot struct{ term Pred }

// Not negates a PostgreSQL boolean, preserving SQL NULL.
func Not(p Pred) Pred { return Pred{rowNot{p}, Bool(), p.nullable} }

func (v rowNot) render(c *typedCompiler) (string, error) {
	part, err := renderRowPredicate(c, v.term)
	return "(NOT " + part + ")", err
}

type rowNull struct {
	value expressionPart
	not   bool
}

// IsNull tests SQL NULL and always returns a non-null boolean.
func IsNull[V any](v Expr[V]) Pred { return Pred{rowNull{value: v.part}, Bool(), false} }

// IsNotNull tests non-NULL and always returns a non-null boolean.
func IsNotNull[V any](v Expr[V]) Pred { return Pred{rowNull{value: v.part, not: true}, Bool(), false} }

func (v rowNull) render(c *typedCompiler) (string, error) {
	if v.value == nil {
		return "", fmt.Errorf("tabula: IS NULL requires an expression")
	}
	part, err := v.value.render(c)
	op := " IS NULL)"
	if v.not {
		op = " IS NOT NULL)"
	}
	return "(" + part + op, err
}

type rowBoolTest struct {
	value expressionPart
	kind  catalogType
	op    string
}

// IsTrue tests a boolean expression for TRUE (never returns NULL).
func IsTrue(v Expr[bool]) Pred {
	return Pred{rowBoolTest{v.part, typeID(v.kind), "IS TRUE"}, Bool(), false}
}

// IsFalse tests a boolean expression for FALSE (never returns NULL).
func IsFalse(v Expr[bool]) Pred {
	return Pred{rowBoolTest{v.part, typeID(v.kind), "IS FALSE"}, Bool(), false}
}

func (v rowBoolTest) render(c *typedCompiler) (string, error) {
	if v.value == nil || !nativeType(v.kind, "bool") {
		return "", fmt.Errorf("tabula: %s requires pg_catalog.bool", v.op)
	}
	part, err := v.value.render(c)
	return "(" + part + " " + v.op + ")", err
}

// In tests membership in a nonempty, fixed list of typed expressions. Use Any
// with an array input when the list length varies between calls.
func In[V any](value, first Expr[V], rest ...Expr[V]) Pred {
	list := membership{value: value.part, valid: sameSQLType(typeID(value.kind), typeID(first.kind)), members: []expressionPart{first.part}}
	nullable := value.nullable || first.nullable
	for _, item := range rest {
		list.valid = list.valid && sameSQLType(typeID(value.kind), typeID(item.kind))
		list.members = append(list.members, item.part)
		nullable = nullable || item.nullable
	}
	return Pred{list, Bool(), nullable}
}

// Any tests equality with any element of a PostgreSQL array declared with
// ArrayOf. An empty array yields false and a NULL array yields NULL.
func Any[V any](value Expr[V], array Expr[[]V]) Pred {
	element := typeID(array.kind).Element
	return Pred{membership{value: value.part, members: []expressionPart{array.part}, array: true,
		valid: element != nil && sameSQLType(typeID(value.kind), *element)}, Bool(), true}
}

type membership struct {
	value   expressionPart
	members []expressionPart
	array   bool
	valid   bool
}

func (v membership) render(c *typedCompiler) (string, error) {
	if !v.valid || v.value == nil {
		return "", fmt.Errorf("tabula: membership requires the declared element type on both sides")
	}
	left, err := v.value.render(c)
	if err != nil {
		return "", err
	}
	items := make([]string, len(v.members))
	for i, member := range v.members {
		if member == nil {
			return "", fmt.Errorf("tabula: undeclared membership operand")
		}
		items[i], err = member.render(c)
		if err != nil {
			return "", err
		}
	}
	if v.array {
		return "(" + left + " = ANY(" + items[0] + "))", nil
	}
	return "(" + left + " IN (" + strings.Join(items, ", ") + "))", nil
}

// schemaLiteral is a fixed schema constant legal exclusively inside
// ConflictTarget.WhereIndex for partial-index inference. Runtime values must
// always bind through Slot / Input.
type schemaLiteral struct {
	kind    catalogType
	literal string
	err     error
}

// Lit declares a fixed schema constant for ON CONFLICT partial-index inference
// (ConflictTarget.WhereIndex). Only reviewed native int2/int4/int8, bool, and
// text/varchar values without custom encoders are accepted. Using Lit in a
// runtime query or write expression fails at declaration time.
func Lit[V any](kind tabula.PGType[V], value V) Expr[V] {
	id := typeID(kind)
	lit, err := encodeSchemaLiteral(id, value)
	return Expr[V]{part: schemaLiteral{kind: id, literal: lit, err: err}, kind: kind}
}

func (l schemaLiteral) expressionTraits() expressionTraits {
	return expressionTraits{identity: "lit/" + l.kind.Qualified() + "/" + l.literal}
}
func (schemaLiteral) nullableAfterJoin(map[*occurrence]bool) bool { return false }
func (schemaLiteral) render(*typedCompiler) (string, error) {
	return "", fmt.Errorf("tabula: Lit schema constants are permitted only in ConflictTarget.WhereIndex; use Input for runtime values")
}

func encodeSchemaLiteral(kind catalogType, value any) (string, error) {
	if kind.Encoder != nil || kind.Element != nil || kind.Schema != "pg_catalog" {
		return "", fmt.Errorf("tabula: index schema values require a reviewed native type without an encoder")
	}
	v := reflect.ValueOf(value)
	if !v.IsValid() || v.Type() != kind.GoType {
		return "", fmt.Errorf("tabula: incompatible index schema value")
	}
	var literal string
	switch kind.Name {
	case "int2", "int4", "int8":
		if v.Kind() < reflect.Int || v.Kind() > reflect.Int64 {
			break
		}
		n := v.Int()
		if kind.Name == "int2" && (n < -32768 || n > 32767) ||
			kind.Name == "int4" && (n < -2147483648 || n > 2147483647) {
			break
		}
		literal = strconv.FormatInt(n, 10)
	case "bool":
		if v.Kind() == reflect.Bool {
			literal = strings.ToUpper(strconv.FormatBool(v.Bool()))
		}
	case "text", "varchar":
		if v.Kind() == reflect.String && utf8.ValidString(v.String()) && !strings.ContainsRune(v.String(), 0) {
			// Explicit escape string is independent of standard_conforming_strings.
			literal = "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(v.String()) + "'"
		}
	}
	if literal == "" {
		return "", fmt.Errorf("tabula: unsupported index schema value type or range")
	}
	return kind.Cast(literal), nil
}

func checkRowBool(p Pred) error {
	if p.part == nil || !sameSQLType(typeID(p.kind), typeID(Bool())) {
		return fmt.Errorf("tabula: predicate requires a declared pg_catalog.bool expression")
	}
	return nil
}

func renderRowPredicate(c *typedCompiler, p Pred) (string, error) {
	if err := checkRowBool(p); err != nil {
		return "", err
	}
	return p.part.render(c)
}

func checkRowExpr(p expressionPart, visit func(expressionPart) error) error {
	return checkPhaseExpr(p, visit, false)
}

func checkResultExpr(p expressionPart, visit func(expressionPart) error) error {
	return checkPhaseExpr(p, visit, true)
}

func checkPhaseExpr(p expressionPart, visit func(expressionPart) error, windows bool) error {
	switch n := p.(type) {
	case conjunction:
		for _, term := range n {
			if err := checkRowBool(term); err != nil {
				return err
			}
		}
	case rowOr:
		for _, term := range n {
			if err := checkRowBool(term); err != nil {
				return err
			}
		}
	case rowNot:
		if err := checkRowBool(n.term); err != nil {
			return err
		}
	}
	traits, ok := expressionStructure(p)
	if !ok {
		return fmt.Errorf("tabula: unsupported or undeclared row expression")
	}
	if traits.aggregate && visit == nil {
		return fmt.Errorf("tabula: aggregate outside result projection")
	}
	if traits.window && !windows {
		return fmt.Errorf("tabula: window outside result projection or final ordering")
	}
	if visit != nil {
		if err := visit(p); err != nil {
			return err
		}
	}
	for _, child := range traits.children {
		next := visit
		if traits.aggregate {
			next = nil
		}
		if err := checkPhaseExpr(child, next, windows && !traits.aggregate && !traits.window); err != nil {
			return err
		}
	}
	return nil
}

// nullExtended reports whether a LEFT JOIN introduces additional NULLs.
func nullExtended(part expressionPart, outer map[*occurrence]bool) bool {
	if len(outer) == 0 {
		return false
	}
	propagates := func(p Pred) bool { return nullExtended(p.part, outer) }
	switch n := part.(type) {
	case describedExpression:
		return n.nullableAfterJoin(outer)
	case *fieldRef:
		return outer[n.source]
	case comparison:
		return n.op != "IS DISTINCT FROM" && n.op != "IS NOT DISTINCT FROM" &&
			(nullExtended(n.left, outer) || nullExtended(n.right, outer))
	case rowOr:
		return slices.ContainsFunc(n, propagates)
	case conjunction:
		return slices.ContainsFunc(n, propagates)
	case rowNot:
		return propagates(n.term)
	case membership:
		return nullExtended(n.value, outer) || slices.ContainsFunc(n.members, func(p expressionPart) bool { return nullExtended(p, outer) })
	default:
		return false
	}
}
