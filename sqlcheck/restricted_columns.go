package sqlcheck

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/pgstmt"
)

type RestrictedColumnRule struct {
	Relation          string
	Column            string
	AllowedStatements []string
}

type Violation struct {
	Definition string
	Statement  string
	Relation   string
	Column     string
	Reason     string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s.%s: %s.%s: %s", v.Definition, v.Statement, v.Relation, v.Column, v.Reason)
}

type compiledRestrictedRule struct {
	rule    RestrictedColumnRule
	schema  string
	table   string
	column  string
	allowed map[string]bool
}

func compileRestrictedRules(rules []RestrictedColumnRule) []compiledRestrictedRule {
	out := make([]compiledRestrictedRule, 0, len(rules))
	for _, r := range rules {
		schema, table, ok := parseRestrictedRelation(r.Relation)
		if !ok {
			continue
		}
		col, ok := parseRestrictedIdent(r.Column)
		if !ok {
			continue
		}
		allowed := make(map[string]bool, len(r.AllowedStatements))
		for _, name := range r.AllowedStatements {
			trimmed := strings.TrimSpace(name)
			if trimmed != "" {
				allowed[trimmed] = true
			}
		}
		out = append(out, compiledRestrictedRule{
			rule:    r,
			schema:  schema,
			table:   table,
			column:  col,
			allowed: allowed,
		})
	}
	return out
}

func parseRestrictedRelation(raw string) (schema, table string, ok bool) {
	tokens := pgstmt.Lex(raw)
	switch len(tokens) {
	case 1:
		if isIdentToken(tokens[0]) {
			return "", tokens[0].Text, true
		}
	case 3:
		if isIdentToken(tokens[0]) && tokens[1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) && isIdentToken(tokens[2]) {
			return tokens[0].Text, tokens[2].Text, true
		}
	}
	return "", "", false
}

func parseRestrictedIdent(raw string) (string, bool) {
	tokens := pgstmt.Lex(raw)
	if len(tokens) == 1 && isIdentToken(tokens[0]) {
		return tokens[0].Text, true
	}
	return "", false
}

func (r compiledRestrictedRule) allowsStatement(def tabula.Definition, stmtKey string) bool {
	if len(r.allowed) == 0 {
		return false
	}
	if r.allowed[def.Name+"."+stmtKey] || r.allowed[def.Name+"/"+stmtKey] {
		return true
	}
	if stmtKey != "sql" && r.allowed[stmtKey] {
		return true
	}
	if queryKey := def.StatementQueries[stmtKey]; queryKey != "" && r.allowed[queryKey] {
		return true
	}
	return false
}

func (r compiledRestrictedRule) matchesRelation(schema, table string) bool {
	if r.table != table {
		return false
	}
	if r.schema != "" && schema != "" {
		return r.schema == schema
	}
	return true
}

func CheckRestrictedSelectColumns(defs []tabula.Definition, rules []RestrictedColumnRule) []Violation {
	compiled := compileRestrictedRules(rules)
	if len(compiled) == 0 || len(defs) == 0 {
		return nil
	}
	var violations []Violation
	for _, def := range defs {
		for _, stmtKey := range slices.Sorted(maps.Keys(def.Statements)) {
			query := def.Statements[stmtKey]
			var active []compiledRestrictedRule
			for _, r := range compiled {
				if !r.allowsStatement(def, stmtKey) {
					active = append(active, r)
				}
			}
			if len(active) == 0 {
				continue
			}
			violations = append(violations, checkStatementRestrictedColumns(def.Name, stmtKey, query, active)...)
		}
	}
	slices.SortFunc(violations, func(a, b Violation) int {
		return cmp.Or(
			strings.Compare(a.Definition, b.Definition),
			strings.Compare(a.Statement, b.Statement),
			strings.Compare(a.Relation, b.Relation),
			strings.Compare(a.Column, b.Column),
			strings.Compare(a.Reason, b.Reason),
		)
	})
	return violations
}

type fromRelation struct {
	schema string
	table  string
	alias  string
}

func (f fromRelation) matchesQualifier(q string) bool {
	if f.alias != "" {
		return f.alias == q
	}
	return f.table == q
}

func (f fromRelation) matchesSchemaTable(schema, table string) bool {
	if f.alias != "" {
		return false
	}
	if f.table != table {
		return false
	}
	return f.schema == "" || f.schema == schema
}

type matchedRelation struct {
	rel  fromRelation
	rule compiledRestrictedRule
}

func matchRestrictedRelations(rels []fromRelation, rules []compiledRestrictedRule) []matchedRelation {
	var matched []matchedRelation
	for _, rel := range rels {
		for _, r := range rules {
			if r.matchesRelation(rel.schema, rel.table) {
				matched = append(matched, matchedRelation{rel: rel, rule: r})
			}
		}
	}
	return matched
}

type violationKey struct {
	relation string
	column   string
}

func checkStatementRestrictedColumns(defName, stmtKey, query string, rules []compiledRestrictedRule) []Violation {
	tokens := pgstmt.Lex(query)
	if len(tokens) == 0 {
		return nil
	}
	cteScopes, afterWith := collectCTEScopes(tokens)
	seen := make(map[violationKey]bool)
	var out []Violation
	record := func(r compiledRestrictedRule, reason string) {
		k := violationKey{relation: r.rule.Relation, column: r.rule.Column}
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, Violation{
			Definition: defName,
			Statement:  stmtKey,
			Relation:   r.rule.Relation,
			Column:     r.rule.Column,
			Reason:     reason,
		})
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind != pgstmt.Word {
			continue
		}
		if i > 0 && (tokens[i-1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) || tokens[i-1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "as"})) {
			continue
		}
		switch tok.Text {
		case "select":
			checkSelectBlock(tokens, i, cteScopes[i], rules, record)
		case "insert", "update", "delete", "merge":
			if isDMLStartPos(tokens, i, afterWith) {
				checkDMLBlock(tokens, i, cteScopes[i], rules, record)
			}
		case "table":
			if isTableCommandPos(tokens, i) {
				checkTableCommand(tokens, i, cteScopes[i], rules, record)
			}
		}
	}
	return out
}

func isDMLStartPos(tokens []pgstmt.Token, i int, afterWith map[int]bool) bool {
	if i == 0 || afterWith[i] {
		return true
	}
	prev := tokens[i-1]
	return prev == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) ||
		prev == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ";"})
}

func checkDMLBlock(
	tokens []pgstmt.Token,
	dmlIdx int,
	ctes map[string]bool,
	rules []compiledRestrictedRule,
	record func(compiledRestrictedRule, string),
) {
	stmtEnd := len(tokens)
	retIdx := -1
	depth := 0
	for i := dmlIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == pgstmt.Symbol {
			switch tok.Text {
			case "(":
				depth++
			case ")":
				if depth == 0 {
					stmtEnd = i
					i = len(tokens)
					continue
				}
				depth--
			case ";":
				if depth == 0 {
					stmtEnd = i
					i = len(tokens)
					continue
				}
			}
			continue
		}
		if depth == 0 && retIdx < 0 && tok == (pgstmt.Token{Kind: pgstmt.Word, Text: "returning"}) &&
			tokens[i-1] != (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
			tokens[i-1] != (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) {
			retIdx = i
		}
	}
	if retIdx < 0 || retIdx+1 >= stmtEnd {
		return
	}

	rels := parseDMLRelations(tokens[dmlIdx:retIdx], ctes)
	if len(rels) == 0 {
		return
	}
	matchedRels := matchRestrictedRelations(rels, rules)
	if len(matchedRels) == 0 {
		return
	}
	checkProjectionItems(tokens[retIdx+1:stmtEnd], matchedRels, "RETURNING", record)
}

func parseDMLRelations(tokens []pgstmt.Token, ctes map[string]bool) []fromRelation {
	if len(tokens) < 2 || tokens[0].Kind != pgstmt.Word {
		return nil
	}
	head := tokens[0].Text
	p := 1
	switch head {
	case "insert", "merge":
		if tokens[p] != (pgstmt.Token{Kind: pgstmt.Word, Text: "into"}) {
			return nil
		}
		p++
	case "delete":
		if tokens[p] != (pgstmt.Token{Kind: pgstmt.Word, Text: "from"}) {
			return nil
		}
		p++
	case "update":
	default:
		return nil
	}
	if p < len(tokens) && tokens[p] == (pgstmt.Token{Kind: pgstmt.Word, Text: "only"}) {
		p++
	}
	schema, table, next, ok := parseRelationRef(tokens, p)
	if !ok {
		return nil
	}
	if next < len(tokens) && tokens[next] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "*"}) {
		next++
	}
	var alias string
	if head == "insert" {
		if next < len(tokens) && tokens[next] == (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) {
			alias, next = parseTableAlias(tokens, next)
		}
	} else {
		alias, next = parseTableAlias(tokens, next)
	}
	var rels []fromRelation
	if !(schema == "" && ctes[table]) {
		rels = append(rels, fromRelation{schema: schema, table: table, alias: alias})
	}

	switch head {
	case "update":
		seenSet := false
		depth := 0
		for i := next; i < len(tokens); i++ {
			tok := tokens[i]
			if tok.Kind == pgstmt.Symbol {
				switch tok.Text {
				case "(":
					depth++
				case ")":
					if depth > 0 {
						depth--
					}
				}
				continue
			}
			if depth != 0 || tok.Kind != pgstmt.Word {
				continue
			}
			if !seenSet {
				if tok.Text == "set" {
					seenSet = true
				}
				continue
			}
			if tok.Text == "from" && !isDistinctFromTokens(tokens, i) {
				end := findDMLClauseEnd(tokens, i+1, "where")
				rels = append(rels, parseFromRelations(tokens[i+1:end], ctes)...)
				break
			}
			if tok.Text == "where" {
				break
			}
		}
	case "delete":
		depth := 0
		for i := next; i < len(tokens); i++ {
			tok := tokens[i]
			if tok.Kind == pgstmt.Symbol {
				switch tok.Text {
				case "(":
					depth++
				case ")":
					if depth > 0 {
						depth--
					}
				}
				continue
			}
			if depth != 0 || tok.Kind != pgstmt.Word {
				continue
			}
			if tok.Text == "using" {
				end := findDMLClauseEnd(tokens, i+1, "where")
				rels = append(rels, parseFromRelations(tokens[i+1:end], ctes)...)
				break
			}
			if tok.Text == "where" {
				break
			}
		}
	case "merge":
		depth := 0
		for i := next; i < len(tokens); i++ {
			tok := tokens[i]
			if tok.Kind == pgstmt.Symbol {
				switch tok.Text {
				case "(":
					depth++
				case ")":
					if depth > 0 {
						depth--
					}
				}
				continue
			}
			if depth != 0 || tok.Kind != pgstmt.Word {
				continue
			}
			if tok.Text == "using" {
				end := findDMLClauseEnd(tokens, i+1, "on")
				rels = append(rels, parseFromRelations(tokens[i+1:end], ctes)...)
				break
			}
		}
	}
	return rels
}

func findDMLClauseEnd(tokens []pgstmt.Token, start int, stopWord string) int {
	depth := 0
	for i := start; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == pgstmt.Symbol {
			switch tok.Text {
			case "(":
				depth++
			case ")":
				if depth == 0 {
					return i
				}
				depth--
			case ";":
				if depth == 0 {
					return i
				}
			}
			continue
		}
		if depth == 0 && tok.Kind == pgstmt.Word && (tok.Text == stopWord || tok.Text == "returning") {
			return i
		}
	}
	return len(tokens)
}

func isTableCommandPos(tokens []pgstmt.Token, i int) bool {
	if i == 0 {
		return true
	}
	prev := tokens[i-1]
	if prev == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) || prev == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ";"}) {
		return true
	}
	if prev.Kind == pgstmt.Word {
		switch prev.Text {
		case "union", "intersect", "except", "all", "distinct":
			return true
		}
	}
	return false
}

func checkTableCommand(tokens []pgstmt.Token, start int, ctes map[string]bool, rules []compiledRestrictedRule, record func(compiledRestrictedRule, string)) {
	p := start + 1
	if p < len(tokens) && tokens[p] == (pgstmt.Token{Kind: pgstmt.Word, Text: "only"}) {
		p++
	}
	schema, table, _, ok := parseRelationRef(tokens, p)
	if !ok {
		return
	}
	if schema == "" && ctes[table] {
		return
	}
	for _, r := range rules {
		if r.matchesRelation(schema, table) {
			record(r, "TABLE statement exposes restricted column")
		}
	}
}

func collectCTEScopes(tokens []pgstmt.Token) ([]map[string]bool, map[int]bool) {
	scopes := make([]map[string]bool, len(tokens))
	afterWith := make(map[int]bool)
	var walk func(start, end int, inherited map[string]bool)
	walk = func(start, end int, inherited map[string]bool) {
		cur := maps.Clone(inherited)
		for i := start; i < end; i++ {
			scopes[i] = cur
			if tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "with"}) &&
				(i == start || !isPrevDotOrTimeZone(tokens, i)) {
				next, added := parseWithCTEs(tokens, i, end, cur, walk)
				if len(added) > 0 {
					afterWith[next] = true
					if cur == nil {
						cur = make(map[string]bool, len(added))
					} else {
						cur = maps.Clone(cur)
					}
					for name := range added {
						cur[name] = true
					}
				}
				if next > i {
					i = next - 1
				}
				continue
			}
			if tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
				closeIdx := findMatchingParen(tokens, i, end)
				if closeIdx > i {
					walk(i+1, closeIdx, cur)
					scopes[closeIdx] = cur
					i = closeIdx
				}
			}
		}
	}
	walk(0, len(tokens), nil)
	return scopes, afterWith
}

func isPrevDotOrTimeZone(tokens []pgstmt.Token, i int) bool {
	if i > 0 && tokens[i-1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) {
		return true
	}
	if i > 0 && (tokens[i-1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "timestamp"}) || tokens[i-1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "time"})) &&
		i+2 < len(tokens) && tokens[i+1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "time"}) && tokens[i+2] == (pgstmt.Token{Kind: pgstmt.Word, Text: "zone"}) {
		return true
	}
	return false
}

func parseWithCTEs(
	tokens []pgstmt.Token,
	withIdx, end int,
	inherited map[string]bool,
	walk func(start, end int, inherited map[string]bool),
) (int, map[string]bool) {
	i := withIdx + 1
	recursive := false
	if i < end && tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "recursive"}) {
		recursive = true
		i++
	}
	added := make(map[string]bool)
	for i < end {
		if !isIdentToken(tokens[i]) {
			return i, added
		}
		cteName := tokens[i].Text
		i++
		if i < end && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			closeCols := findMatchingParen(tokens, i, end)
			if closeCols < 0 {
				return i, added
			}
			i = closeCols + 1
		}
		if i >= end || tokens[i] != (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) {
			return i, added
		}
		i++
		if i < end && tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "not"}) {
			i++
		}
		if i < end && tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "materialized"}) {
			i++
		}
		if i >= end || tokens[i] != (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			return i, added
		}
		closeBody := findMatchingParen(tokens, i, end)
		if closeBody < 0 {
			return i, added
		}
		bodyScope := maps.Clone(inherited)
		for name := range added {
			if bodyScope == nil {
				bodyScope = make(map[string]bool)
			}
			bodyScope[name] = true
		}
		if recursive {
			if bodyScope == nil {
				bodyScope = make(map[string]bool)
			}
			bodyScope[cteName] = true
		}
		walk(i+1, closeBody, bodyScope)
		added[cteName] = true
		i = closeBody + 1
		if i < end && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ","}) {
			i++
			continue
		}
		break
	}
	return i, added
}

func checkSelectBlock(
	tokens []pgstmt.Token,
	selectIdx int,
	ctes map[string]bool,
	rules []compiledRestrictedRule,
	record func(compiledRestrictedRule, string),
) {
	p := selectIdx + 1
	if p >= len(tokens) {
		return
	}
	if tokens[p] == (pgstmt.Token{Kind: pgstmt.Word, Text: "all"}) {
		p++
	} else if tokens[p] == (pgstmt.Token{Kind: pgstmt.Word, Text: "distinct"}) {
		p++
		if p < len(tokens) && tokens[p] == (pgstmt.Token{Kind: pgstmt.Word, Text: "on"}) {
			p++
			if p < len(tokens) && tokens[p] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
				closeIdx := findMatchingParen(tokens, p, len(tokens))
				if closeIdx < 0 {
					return
				}
				p = closeIdx + 1
			}
		}
	}

	projStart := p
	projEnd := len(tokens)
	fromIdx := -1
	depth := 0
	for i := projStart; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == pgstmt.Symbol {
			switch tok.Text {
			case "(":
				depth++
			case ")":
				if depth == 0 {
					projEnd = i
					i = len(tokens)
					continue
				}
				depth--
			case ";":
				if depth == 0 {
					projEnd = i
					i = len(tokens)
					continue
				}
			}
			continue
		}
		if depth != 0 || tok.Kind != pgstmt.Word {
			continue
		}
		if tok.Text == "from" {
			if isDistinctFromTokens(tokens, i) {
				continue
			}
			projEnd = i
			fromIdx = i
			break
		}
		if isSelectClauseEnd(tok.Text) || tok.Text == "into" {
			projEnd = i
			break
		}
	}
	if fromIdx < 0 || projEnd <= projStart {
		return
	}

	fromEnd := len(tokens)
	depth = 0
	for i := fromIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == pgstmt.Symbol {
			switch tok.Text {
			case "(":
				depth++
			case ")":
				if depth == 0 {
					fromEnd = i
					i = len(tokens)
					continue
				}
				depth--
			case ";":
				if depth == 0 {
					fromEnd = i
					i = len(tokens)
					continue
				}
			}
			continue
		}
		if depth == 0 && tok.Kind == pgstmt.Word &&
			(isSelectClauseEnd(tok.Text) || (tok.Text == "on" && i+1 < len(tokens) && tokens[i+1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "conflict"}))) {
			fromEnd = i
			break
		}
	}

	rels := parseFromRelations(tokens[fromIdx+1:fromEnd], ctes)
	if len(rels) == 0 {
		return
	}
	matchedRels := matchRestrictedRelations(rels, rules)
	if len(matchedRels) == 0 {
		return
	}
	checkProjectionItems(tokens[projStart:projEnd], matchedRels, "SELECT", record)
}

func checkProjectionItems(
	projTokens []pgstmt.Token,
	matchedRels []matchedRelation,
	clause string,
	record func(compiledRestrictedRule, string),
) {
	items := splitTopLevelComma(projTokens)
	for _, rawItem := range items {
		item := stripProjectionAlias(rawItem)
		if len(item) == 0 {
			continue
		}
		if len(item) == 1 && item[0] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "*"}) {
			for _, m := range matchedRels {
				record(m.rule, clause+" wildcard * exposes restricted column")
			}
			continue
		}
		if len(item) == 3 && isIdentToken(item[0]) &&
			item[1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
			item[2] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "*"}) {
			q := item[0].Text
			for _, m := range matchedRels {
				if m.rel.matchesQualifier(q) {
					record(m.rule, clause+" wildcard "+q+".* exposes restricted column")
				}
			}
			continue
		}
		if len(item) == 5 && isIdentToken(item[0]) &&
			item[1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
			isIdentToken(item[2]) &&
			item[3] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
			item[4] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "*"}) {
			s, t := item[0].Text, item[2].Text
			for _, m := range matchedRels {
				if m.rel.matchesSchemaTable(s, t) {
					record(m.rule, clause+" wildcard "+s+"."+t+".* exposes restricted column")
				}
			}
			continue
		}
		scanProjectionExpr(item, matchedRels, clause, record)
	}
}

func scanProjectionExpr(
	item []pgstmt.Token,
	matchedRels []matchedRelation,
	clause string,
	record func(compiledRestrictedRule, string),
) {
	for i := 0; i < len(item); i++ {
		tok := item[i]
		if tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			if isSubqueryStart(item, i) {
				closeIdx := findMatchingParen(item, i, len(item))
				if closeIdx > i {
					i = closeIdx
					continue
				}
			}
			continue
		}
		if tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ":"}) &&
			i+1 < len(item) && item[i+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ":"}) {
			i = skipTypeName(item, i+2) - 1
			continue
		}
		if tok == (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) {
			i = skipTypeName(item, i+1) - 1
			continue
		}
		if tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "*"}) && i >= 2 &&
			item[i-1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
			item[i-2] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ")"}) {
			for _, m := range matchedRels {
				record(m.rule, clause+" wildcard .* exposes restricted column")
			}
			continue
		}
		if !isIdentToken(tok) {
			continue
		}
		parts := []pgstmt.Token{tok}
		end := i
		for end+2 < len(item) && item[end+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) && isIdentToken(item[end+2]) {
			parts = append(parts, item[end+2])
			end += 2
		}
		if end+2 < len(item) && item[end+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
			item[end+2] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "*"}) {
			if len(parts) == 1 {
				q := parts[0].Text
				for _, m := range matchedRels {
					if m.rel.matchesQualifier(q) {
						record(m.rule, clause+" wildcard "+q+".* exposes restricted column")
					}
				}
			} else if len(parts) == 2 {
				s, t := parts[0].Text, parts[1].Text
				for _, m := range matchedRels {
					if m.rel.matchesSchemaTable(s, t) {
						record(m.rule, clause+" wildcard "+s+"."+t+".* exposes restricted column")
					}
				}
			}
			i = end + 2
			continue
		}
		if end+1 < len(item) && item[end+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			i = end
			continue
		}
		switch len(parts) {
		case 1:
			if parts[0].Kind == pgstmt.Word && isNonColumnKeyword(parts[0].Text) {
				break
			}
			if i >= 2 && item[i-1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) &&
				item[i-2] == (pgstmt.Token{Kind: pgstmt.Word, Text: "extract"}) &&
				end+1 < len(item) && item[end+1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "from"}) {
				break
			}
			for _, m := range matchedRels {
				if m.rule.column == parts[0].Text {
					record(m.rule, clause+" projection references restricted column")
				}
			}
		case 2:
			q, col := parts[0].Text, parts[1].Text
			for _, m := range matchedRels {
				if m.rule.column == col && m.rel.matchesQualifier(q) {
					record(m.rule, clause+" projection references restricted column")
				}
			}
		case 3:
			s, t, col := parts[0].Text, parts[1].Text, parts[2].Text
			for _, m := range matchedRels {
				if m.rule.column == col && m.rel.matchesSchemaTable(s, t) {
					record(m.rule, clause+" projection references restricted column")
				}
			}
		}
		i = end
	}
}

func parseFromRelations(tokens []pgstmt.Token, ctes map[string]bool) []fromRelation {
	var out []fromRelation
	i := 0
	expectSource := true
	for i < len(tokens) {
		tok := tokens[i]
		if !expectSource {
			if tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ","}) {
				expectSource = true
				i++
				continue
			}
			if tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
				closeIdx := findMatchingParen(tokens, i, len(tokens))
				if closeIdx < 0 {
					break
				}
				i = closeIdx + 1
				continue
			}
			if tok.Kind == pgstmt.Word && isJoinStarter(tok.Text) {
				i = skipJoinKeywords(tokens, i)
				expectSource = true
				continue
			}
			i++
			continue
		}

		for i < len(tokens) && tokens[i].Kind == pgstmt.Word && (tokens[i].Text == "lateral" || tokens[i].Text == "only") {
			i++
		}
		if i >= len(tokens) {
			break
		}
		if tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			closeIdx := findMatchingParen(tokens, i, len(tokens))
			if closeIdx < 0 {
				break
			}
			if !isSubqueryStart(tokens, i) {
				out = append(out, parseFromRelations(tokens[i+1:closeIdx], ctes)...)
			}
			i = skipTableAlias(tokens, closeIdx+1)
			expectSource = false
			continue
		}
		schema, table, next, ok := parseRelationRef(tokens, i)
		if !ok {
			i++
			expectSource = false
			continue
		}
		if next < len(tokens) && tokens[next] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			closeCall := findMatchingParen(tokens, next, len(tokens))
			if closeCall < 0 {
				break
			}
			i = closeCall + 1
			if i+1 < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "with"}) &&
				tokens[i+1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "ordinality"}) {
				i += 2
			}
			i = skipTableAlias(tokens, i)
			expectSource = false
			continue
		}
		i = skipTablesample(tokens, next)
		alias, afterAlias := parseTableAlias(tokens, i)
		i = afterAlias
		if !(schema == "" && ctes[table]) {
			out = append(out, fromRelation{schema: schema, table: table, alias: alias})
		}
		expectSource = false
	}
	return out
}

func parseRelationRef(tokens []pgstmt.Token, start int) (schema, table string, next int, ok bool) {
	if start >= len(tokens) || !isIdentToken(tokens[start]) {
		return "", "", start, false
	}
	if start+2 < len(tokens) && tokens[start+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) && isIdentToken(tokens[start+2]) {
		return tokens[start].Text, tokens[start+2].Text, start + 3, true
	}
	return "", tokens[start].Text, start + 1, true
}

func skipTablesample(tokens []pgstmt.Token, i int) int {
	if i < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "tablesample"}) {
		i += 2
		if i < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
			if closeIdx := findMatchingParen(tokens, i, len(tokens)); closeIdx >= 0 {
				i = closeIdx + 1
			}
		}
		if i < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "repeatable"}) {
			i++
			if i < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
				if closeIdx := findMatchingParen(tokens, i, len(tokens)); closeIdx >= 0 {
					i = closeIdx + 1
				}
			}
		}
	}
	return i
}

func parseTableAlias(tokens []pgstmt.Token, i int) (string, int) {
	if i >= len(tokens) {
		return "", i
	}
	hasAS := false
	if tokens[i] == (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) {
		hasAS = true
		i++
	}
	if i >= len(tokens) || !isIdentToken(tokens[i]) {
		return "", i
	}
	if !hasAS && tokens[i].Kind == pgstmt.Word && isFromClauseStopWord(tokens[i].Text) {
		return "", i
	}
	alias := tokens[i].Text
	i++
	if i < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
		if closeIdx := findMatchingParen(tokens, i, len(tokens)); closeIdx >= 0 {
			i = closeIdx + 1
		}
	}
	return alias, i
}

func skipTableAlias(tokens []pgstmt.Token, i int) int {
	_, next := parseTableAlias(tokens, i)
	return next
}

func stripProjectionAlias(item []pgstmt.Token) []pgstmt.Token {
	n := len(item)
	if n >= 3 && item[n-2] == (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) && isIdentToken(item[n-1]) {
		return item[:n-2]
	}
	if n >= 2 && isIdentToken(item[n-1]) {
		last := item[n-1]
		if last.Kind == pgstmt.Word && isExprEndKeyword(last.Text) {
			return item
		}
		prev := item[n-2]
		if canPrecedeBareAlias(prev) {
			return item[:n-1]
		}
	}
	return item
}

func canPrecedeBareAlias(prev pgstmt.Token) bool {
	switch prev.Kind {
	case pgstmt.Literal, pgstmt.Quoted:
		return true
	case pgstmt.Symbol:
		return prev.Text == ")" || prev.Text == "]" ||
			(len(prev.Text) >= 2 && prev.Text[0] == '$') ||
			(len(prev.Text) == 1 && prev.Text[0] >= '0' && prev.Text[0] <= '9')
	case pgstmt.Word:
		return !isPrefixOperatorKeyword(prev.Text)
	default:
		return false
	}
}

func isExprEndKeyword(w string) bool {
	switch w {
	case "end", "null", "true", "false", "unknown", "default", "distinct",
		"current_date", "current_time", "current_timestamp", "current_user",
		"session_user", "user", "localtime", "localtimestamp":
		return true
	}
	return false
}

func isPrefixOperatorKeyword(w string) bool {
	switch w {
	case "not", "and", "or", "is", "in", "like", "ilike", "similar", "between",
		"case", "when", "then", "else", "as", "from", "at", "time", "zone",
		"cast", "collate", "distinct", "over", "filter", "within", "order",
		"by", "partition", "escape", "variadic", "any", "all", "some", "exists",
		"interval", "timestamp", "date", "character", "double", "varying",
		"without", "with", "array", "to":
		return true
	}
	return false
}

func isNonColumnKeyword(w string) bool {
	switch w {
	case "null", "true", "false", "unknown", "default", "and", "or", "not",
		"is", "in", "like", "ilike", "similar", "to", "between", "case", "when",
		"then", "else", "end", "cast", "as", "distinct", "from", "for", "at",
		"time", "zone", "interval", "collate", "over", "partition", "order",
		"by", "asc", "desc", "nulls", "first", "last", "rows", "range", "groups",
		"unbounded", "preceding", "following", "current", "row", "exclude",
		"filter", "where", "within", "group", "any", "all", "some", "exists",
		"array", "variadic", "both", "leading", "trailing", "escape",
		"current_date", "current_time", "current_timestamp", "current_user",
		"session_user", "user", "localtime", "localtimestamp":
		return true
	}
	return false
}

func isSelectClauseEnd(w string) bool {
	switch w {
	case "where", "group", "having", "window", "order", "limit", "offset",
		"fetch", "for", "union", "intersect", "except", "returning":
		return true
	}
	return false
}

func isJoinStarter(w string) bool {
	switch w {
	case "join", "inner", "left", "right", "full", "cross", "natural":
		return true
	}
	return false
}

func skipJoinKeywords(tokens []pgstmt.Token, i int) int {
	for i < len(tokens) && tokens[i].Kind == pgstmt.Word {
		switch tokens[i].Text {
		case "natural", "inner", "left", "right", "full", "outer", "cross":
			i++
		case "join":
			return i + 1
		default:
			return i
		}
	}
	return i
}

func isFromClauseStopWord(w string) bool {
	switch w {
	case "on", "using", "where", "group", "having", "window", "order", "limit",
		"offset", "fetch", "for", "union", "intersect", "except",
		"join", "inner", "left", "right", "full", "outer", "cross", "natural",
		"set", "returning":
		return true
	}
	return false
}

func isDistinctFromTokens(tokens []pgstmt.Token, i int) bool {
	if i < 2 || tokens[i-1] != (pgstmt.Token{Kind: pgstmt.Word, Text: "distinct"}) {
		return false
	}
	if tokens[i-2] == (pgstmt.Token{Kind: pgstmt.Word, Text: "is"}) {
		return true
	}
	return i >= 3 && tokens[i-2] == (pgstmt.Token{Kind: pgstmt.Word, Text: "not"}) &&
		tokens[i-3] == (pgstmt.Token{Kind: pgstmt.Word, Text: "is"})
}

func isSubqueryStart(tokens []pgstmt.Token, openIdx int) bool {
	p := openIdx + 1
	for p < len(tokens) && tokens[p] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
		p++
	}
	if p >= len(tokens) || tokens[p].Kind != pgstmt.Word {
		return false
	}
	switch tokens[p].Text {
	case "select", "with", "table", "values":
		return true
	}
	return false
}

func skipTypeName(tokens []pgstmt.Token, start int) int {
	i := start
	if i >= len(tokens) || !isIdentToken(tokens[i]) {
		return i
	}
	if i+2 < len(tokens) && tokens[i+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) && isIdentToken(tokens[i+2]) {
		i += 3
	} else {
		word := func(pos int, text string) bool {
			return pos < len(tokens) && tokens[pos] == (pgstmt.Token{Kind: pgstmt.Word, Text: text})
		}
		if tokens[i].Kind == pgstmt.Word {
			i = skipMultiWordCastType(tokens, i, word) + 1
		} else {
			i++
		}
	}
	if i < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
		if closeIdx := findMatchingParen(tokens, i, len(tokens)); closeIdx >= 0 {
			i = closeIdx + 1
		}
	}
	for i+1 < len(tokens) && tokens[i] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "["}) &&
		tokens[i+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "]"}) {
		i += 2
	}
	return i
}

func splitTopLevelComma(tokens []pgstmt.Token) [][]pgstmt.Token {
	var out [][]pgstmt.Token
	depth := 0
	start := 0
	for i, tok := range tokens {
		if tok.Kind == pgstmt.Symbol {
			switch tok.Text {
			case "(":
				depth++
			case ")":
				depth--
			case ",":
				if depth == 0 {
					out = append(out, tokens[start:i])
					start = i + 1
				}
			}
		}
	}
	if start < len(tokens) {
		out = append(out, tokens[start:])
	}
	return out
}

func findMatchingParen(tokens []pgstmt.Token, openIdx, end int) int {
	if openIdx >= end || tokens[openIdx] != (pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}) {
		return -1
	}
	depth := 1
	for i := openIdx + 1; i < end; i++ {
		switch tokens[i] {
		case pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}:
			depth++
		case pgstmt.Token{Kind: pgstmt.Symbol, Text: ")"}:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isIdentToken(t pgstmt.Token) bool {
	return t.Kind == pgstmt.Word || t.Kind == pgstmt.Quoted
}
