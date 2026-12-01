package sqlcheck

import (
	"go/ast"
	"go/types"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

// Source receiver types distinguish function and advisory operations, including
// method values that escape the scope of their bound session.
func effectPlanReceiver(receiver, method string) string {
	switch receiver {
	case planPkgPath:
		switch strings.TrimPrefix(method, "Try") {
		case "DefineAdvisoryLock":
			return planPkgPath + ".BoundAdvisoryLockPlan"
		case "DefineRoutine":
			return planPkgPath + ".BoundRoutinePlan"
		}
	case planPkgPath + ".BoundAdvisoryLockPlan":
		if method == "Acquire" {
			return receiver
		}
	case planPkgPath + ".BoundRoutinePlan":
		if method == "One" || method == "All" {
			return receiver
		}
	}
	return ""
}

func typedPlanSiteKind(receiver, method string) string {
	if effectPlanReceiver(receiver, method) != "" {
		return "typed_plan"
	}
	if receiver == planPkgPath && rowDeclaration(method) || rowExecutionMethod(receiver, method) || writePlanReceiver(receiver, method) != "" {
		return "typed_rows"
	}
	return ""
}

func (site SQLSite) matchesTypedShape(key, plan string, shape tabula.StatementShape, d tabula.Definition) bool {
	if site.Kind == "typed_rows" {
		if writePlanReceiver(site.Receiver, site.Method) != "" {
			return site.matchesWriteShape(key, plan, shape)
		}
		if singleRowMethod(site.Method) {
			return matchesSingleRow(key, plan, site.Method, shape, d)
		}
		if site.Receiver == planPkgPath+".BoundReadPlan" {
			switch site.Method {
			case "Page", "List", "Count", "Exists":
				return matchesReadList(key, plan, site.Method)
			}
		}
		return matchesRowMethod(key, plan, site.Method)
	}
	switch effectPlanReceiver(site.Receiver, site.Method) {
	case planPkgPath + ".BoundAdvisoryLockPlan":
		return key == plan+".lock" && shape.Effects == tabula.EffectRead|tabula.EffectAdvisoryLock &&
			len(shape.Routines) == 0 && len(shape.Access) == 0
	case planPkgPath + ".BoundRoutinePlan":
		if key != plan+".call" || len(shape.Routines) != 1 {
			return false
		}
		r := shape.Routines[0]
		effects := tabula.EffectWrite
		if r.ReadOnly {
			effects = tabula.EffectRead
		}
		return shape.Effects == effects && (site.Method != "One" || !r.ReturnsSet) && (site.Method != "All" || r.ReturnsSet)
	}
	return false
}

func rowDeclaration(name string) bool {
	switch strings.TrimPrefix(name, "Try") {
	case "DefineExists", "DefineRead", "DefineTableRead":
		return true
	}
	return false
}

func rowExecutionMethod(recv, method string) bool {
	switch recv {
	case planPkgPath + ".BoundReadPlan":
		return method == "Find" || method == "Page" || method == "List" || method == "Count" || method == "Exists" || singleRowMethod(method)
	case planPkgPath + ".BoundExistsPlan":
		return method == "Exists"
	}
	return false
}

func singleRowMethod(method string) bool {
	switch strings.TrimSuffix(method, "For") {
	case "One", "MaybeOne", "First", "MaybeFirst":
		return true
	}
	return false
}

func pkgCallName(info *types.Info, call *ast.CallExpr) (pkg, name string) {
	var id *ast.Ident
	switch f := unwrapCallTarget(call.Fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	}
	fn, ok := info.Uses[id].(*types.Func)
	if ok && fn.Pkg() != nil {
		return fn.Pkg().Path(), fn.Name()
	}
	return "", ""
}

func isTryPlanHandle(info *types.Info, call *ast.CallExpr) bool {
	pkg, name := pkgCallName(info, call)
	switch pkg {
	case tabulaPkgPath:
		return name == "TryDefine" || name == "TryDefinePlanSource"
	case planPkgPath:
		return name == "TryMapTable" || strings.HasPrefix(name, "Try") && typedPlanSiteKind(planPkgPath, name) != ""
	default:
		return false
	}
}

func (s inventorySource) rowPlan(expr ast.Expr, depth int) (definition, key string) {
	if depth >= 64 {
		return "", ""
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return s.rowPlan(s.initializers[s.info.Uses[e]], depth+1)
	case *ast.CallExpr:
		pkg, name := pkgCallName(s.info, e)
		if pkg == planPkgPath && typedPlanSiteKind(planPkgPath, name) != "" && len(e.Args) > 1 {
			key, _ = s.constantString(e.Args[1])
			return s.definitionName(e.Args[0]), key
		}
		if selector, ok := unwrapCallTarget(e.Fun).(*ast.SelectorExpr); ok && selector.Sel.Name == "Bind" {
			if sel := s.info.Selections[selector]; sel != nil {
				_, recv := methodReceiverNames(sel)
				switch recv {
				case planPkgPath + ".ReadPlan", planPkgPath + ".ExistsPlan", planPkgPath + ".WritePlan", planPkgPath + ".ReturningPlan", planPkgPath + ".RoutinePlan", planPkgPath + ".AdvisoryLockPlan":
					return s.rowPlan(methodReceiver(selector, sel, e), depth+1)
				}
			}
		}
	}
	return "", ""
}

// Only final registrations and their bound methods are execution roots. Query
// builders and intermediate common tables acquire the final owner's inventory.
func writePlanReceiver(receiver, method string) string {
	switch receiver {
	case "", planPkgPath:
		switch strings.TrimPrefix(method, "Try") {
		case "DefineWrite":
			return planPkgPath + ".BoundWritePlan"
		case "DefineReturning", "DefineTableReturning":
			return planPkgPath + ".BoundReturningPlan"
		}
	case planPkgPath + ".BoundWritePlan":
		if method == "Exec" || method == "ExecFor" || method == "ExecBatch" {
			return receiver
		}
	case planPkgPath + ".BoundReturningPlan":
		if method == "All" || method == "AllFor" || method == "AllBatch" || method == "Iter" || method == "IterFor" {
			return receiver
		}
	}
	return ""
}

func (site SQLSite) matchesWriteShape(key, plan string, shape tabula.StatementShape) bool {
	if shape.Effects&tabula.EffectWrite == 0 {
		return false
	}
	tail, ok := strings.CutPrefix(key, plan+".")
	if !ok {
		return false
	}
	scope, tail, ok := strings.Cut(tail, ".")
	if !ok || scope != "global" && scope != "rls" && scope != "scoped" && scope != "unscoped" {
		return false
	}
	form, rest, _ := strings.Cut(tail, ".")
	fixed := tail == "write"
	filteredWrite := form == "write" && (tail == "write" || rest != "") && writeShapeFilters(rest)
	set, filters, hasFilters := strings.Cut(rest, ".")
	setForm := form == "set" && inventoryShapeLabel(set) && (!hasFilters || filters != "") && writeShapeFilters(filters)
	batch := false
	if form == "rows" {
		size, err := strconv.Atoi(rest)
		batch = err == nil && size > 0 && strconv.Itoa(size) == rest
	}
	returns := len(shape.Result) > 0
	switch strings.TrimPrefix(site.Method, "Try") {
	case "DefineWrite":
		return !returns && (filteredWrite || setForm || batch)
	case "DefineReturning", "DefineTableReturning":
		return returns && (filteredWrite || setForm || batch)
	case "Exec":
		return !returns && fixed
	case "ExecFor":
		return !returns && (filteredWrite || setForm)
	case "ExecBatch":
		return !returns && batch
	case "All", "Iter":
		return returns && fixed
	case "AllFor", "IterFor":
		return returns && (filteredWrite || setForm)
	case "AllBatch":
		return returns && batch
	}
	return false
}

func writeShapeFilters(tail string) bool {
	if tail == "" {
		return true
	}
	names, ok := strings.CutPrefix(tail, "where.")
	if !ok {
		return false
	}
	seen := make(map[string]bool)
	for name := range strings.SplitSeq(names, "+") {
		if !inventoryShapeLabel(name) || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func inventoryShapeLabel(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			continue
		}
		return false
	}
	return true
}
