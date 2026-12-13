package tabula

import (
	"fmt"
	"slices"
	"strings"

	"github.com/0xJean/tabula/internal/pgstmt"
)

type SessionGuardConfig struct {
	VariablePrefixes           []string
	ForbidRole                 bool
	ForbidSessionAuthorization bool
	ForbidSetConfig            bool
	ForbidVariableReads        bool
}

func NewSessionGuard(cfg SessionGuardConfig) (func(string) error, error) {
	prefixes := slices.Clone(cfg.VariablePrefixes)
	for i, p := range prefixes {
		if p == "" || strings.TrimSpace(p) != p {
			return nil, fmt.Errorf("invalid session variable prefix %q", p)
		}
		prefixes[i] = strings.ToLower(p)
	}
	if cfg.ForbidVariableReads && len(prefixes) == 0 {
		return nil, fmt.Errorf("ForbidVariableReads requires VariablePrefixes")
	}
	cfg.VariablePrefixes = prefixes
	compiled := compileSessionGuard(cfg, false)
	return compiled.checkQuery, nil
}

func (g compiledSessionGuard) checkQuery(query string) error {
	if !g.restricted && !g.cfg.ForbidVariableReads {
		return nil
	}
	var buf [128]pgstmt.Token
	toks, ok := pgstmt.LexInto(buf[:0], query, true)
	if !ok {
		return fmt.Errorf("%w: invalid or ambiguous string literal", ErrForbiddenStatement)
	}
	return g.check(toks)
}

func tokenLower(tok pgstmt.Token) string {
	switch tok.Kind {
	case pgstmt.Word, pgstmt.Symbol:
		return tok.Text
	case pgstmt.Quoted:
		return asciiLowerFast(tok.Text)
	default:
		return ""
	}
}

func asciiLowerFast(s string) string {
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}

type compiledSessionGuard struct {
	cfg         SessionGuardConfig
	readOnlyTx  bool
	guardsState bool
	restricted  bool
}

func compileSessionGuard(cfg SessionGuardConfig, readOnlyTx bool) compiledSessionGuard {
	guardsState := cfg.ForbidRole || cfg.ForbidSessionAuthorization || len(cfg.VariablePrefixes) > 0 || readOnlyTx
	return compiledSessionGuard{
		cfg:         cfg,
		readOnlyTx:  readOnlyTx,
		guardsState: guardsState,
		restricted:  guardsState || cfg.ForbidSetConfig,
	}
}

func (g compiledSessionGuard) protected(name string) bool {
	name = asciiLowerFast(name)
	if g.restricted && (name == "standard_conforming_strings" || name == "backslash_quote") {
		return true
	}
	if g.readOnlyTx && (name == "transaction_read_only" || name == "default_transaction_read_only") {
		return true
	}
	if g.cfg.ForbidRole && name == "role" || g.cfg.ForbidSessionAuthorization && name == "session_authorization" {
		return true
	}
	return protectedVariable(g.cfg.VariablePrefixes, name)
}

func isDynamicSQLFunction(name string) bool {
	switch name {
	case "query_to_xml", "query_to_xmlschema", "query_to_xml_and_xmlschema",
		"cursor_to_xml", "cursor_to_xmlschema",
		"table_to_xml", "table_to_xmlschema", "table_to_xml_and_xmlschema",
		"schema_to_xml", "schema_to_xmlschema", "schema_to_xml_and_xmlschema",
		"database_to_xml", "database_to_xmlschema", "database_to_xml_and_xmlschema",
		"dblink", "dblink_exec", "dblink_send_query", "dblink_open", "dblink_connect", "dblink_connect_u":
		return true
	default:
		return false
	}
}

func (g compiledSessionGuard) check(t []pgstmt.Token) error {
	if g.cfg.ForbidVariableReads && readsSettingsView(t) {
		return fmt.Errorf("%w: pg_settings", ErrForbiddenStatement)
	}
	at := func(i int) string {
		if i < len(t) {
			return tokenLower(t[i])
		}
		return ""
	}
	start := true
	for i, tok := range t {
		if g.restricted && tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "u&"}) {
			return fmt.Errorf("%w: escaped identifier", ErrForbiddenStatement)
		}
		if tok.Kind == pgstmt.Symbol && tok.Text == ";" {
			start = true
			continue
		}
		if at(i) == "set_config" && at(i+1) == "(" {
			literalKey := i+3 < len(t) && t[i+2].Kind == pgstmt.Literal && at(i+3) == "," && !strings.Contains(t[i+2].Text, "\\")
			if g.cfg.ForbidSetConfig || g.guardsState && (!literalKey || g.protected(t[i+2].Text)) {
				return fmt.Errorf("%w: set_config", ErrForbiddenStatement)
			}
		}
		if g.restricted && isDynamicSQLFunction(at(i)) && at(i+1) == "(" {
			return fmt.Errorf("%w: %s", ErrForbiddenStatement, at(i))
		}
		if g.restricted && at(i) == "update" && settingsRelation(t, i+1) {
			return fmt.Errorf("%w: pg_settings update", ErrForbiddenStatement)
		}
		if g.cfg.ForbidVariableReads {
			if at(i) == "current_setting" && at(i+1) == "(" {
				literalKey := i+3 < len(t) && t[i+2].Kind == pgstmt.Literal && (at(i+3) == "," || at(i+3) == ")") && !strings.Contains(t[i+2].Text, "\\")
				if !literalKey || protectedVariable(g.cfg.VariablePrefixes, t[i+2].Text) {
					return fmt.Errorf("%w: current_setting", ErrForbiddenStatement)
				}
			}
			if (at(i) == "pg_show_all_settings" || at(i) == "pg_show_all_file_settings") && at(i+1) == "(" {
				return fmt.Errorf("%w: %s", ErrForbiddenStatement, at(i))
			}
		}
		if !start {
			continue
		}
		start = false
		op := at(i)
		if g.restricted && tok.Kind == pgstmt.Word {
			switch op {
			case "do":
				return fmt.Errorf("%w: DO", ErrForbiddenStatement)
			case "create", "alter", "drop", "grant", "revoke", "truncate", "load", "call", "execute":
				return fmt.Errorf("%w: %s", ErrForbiddenStatement, op)
			}
		}
		if g.guardsState && tok.Kind == pgstmt.Word {
			switch op {
			case "commit", "end", "abort":
				return fmt.Errorf("%w: transaction control (%s)", ErrForbiddenStatement, op)
			case "prepare":
				if i+1 < len(t) && t[i+1] == (pgstmt.Token{Kind: pgstmt.Word, Text: "transaction"}) {
					return fmt.Errorf("%w: transaction control (prepare transaction)", ErrForbiddenStatement)
				}
			case "rollback":
				n := i + 1
				if at(n) == "work" || at(n) == "transaction" {
					n++
				}
				if at(n) != "to" {
					return fmt.Errorf("%w: transaction control (rollback)", ErrForbiddenStatement)
				}
			}
		}
		if op == "discard" && at(i+1) == "all" && g.guardsState {
			return fmt.Errorf("%w: discard all", ErrForbiddenStatement)
		}
		if g.cfg.ForbidVariableReads && op == "show" {
			name, _ := collectDottedName(t, i+1)
			if name == "all" || protectedVariable(g.cfg.VariablePrefixes, name) {
				return fmt.Errorf("%w: show %s", ErrForbiddenStatement, name)
			}
		}
		if op != "set" && op != "reset" {
			continue
		}
		n := i + 1
		if op == "set" && hasSetModifier(t[n:]) {
			n++
		}
		name, nextIdx := collectDottedName(t, n)
		if g.readOnlyTx && op == "set" {
			if name == "transaction" ||
				name == "characteristics" && at(nextIdx) == "as" && at(nextIdx+1) == "transaction" && setsAccessMode(t[nextIdx+2:]) {
				return fmt.Errorf("%w: set transaction", ErrForbiddenStatement)
			}
		}
		if (op == "reset" && name == "all" && g.guardsState) ||
			(g.cfg.ForbidSessionAuthorization && name == "session" && at(nextIdx) == "authorization") ||
			g.protected(name) {
			return fmt.Errorf("%w: %s %s", ErrForbiddenStatement, op, name)
		}
	}
	return nil
}

func readsSettingsView(t []pgstmt.Token) bool {
	hasCandidate := false
	for _, tok := range t {
		if (tok.Kind == pgstmt.Word || tok.Kind == pgstmt.Quoted) &&
			(tok.Text == "pg_settings" || tok.Text == "pg_file_settings") {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return false
	}
	bare := pgstmt.Token{Kind: pgstmt.Word, Text: "pg_settings"}
	quoted := pgstmt.Token{Kind: pgstmt.Quoted, Text: "pg_settings"}
	bareFile := pgstmt.Token{Kind: pgstmt.Word, Text: "pg_file_settings"}
	quotedFile := pgstmt.Token{Kind: pgstmt.Quoted, Text: "pg_file_settings"}

	var targets bool
	var outer []bool
	var prev pgstmt.Token
	for i, tok := range t {
		switch tok {
		case bare, quoted, bareFile, quotedFile:
			if !targets && prev != (pgstmt.Token{Kind: pgstmt.Word, Text: "as"}) {
				return true
			}
		case pgstmt.Token{Kind: pgstmt.Symbol, Text: "("}:
			outer = append(outer, targets)
			targets = false
		case pgstmt.Token{Kind: pgstmt.Symbol, Text: ")"}:
			if n := len(outer); n > 0 {
				targets = outer[n-1]
				outer = outer[:n-1]
			}
		case pgstmt.Token{Kind: pgstmt.Symbol, Text: ";"}:
			targets = false
			outer = outer[:0]
		case pgstmt.Token{Kind: pgstmt.Word, Text: "select"}:
			targets = startsSelectList(t[:i])
		case pgstmt.Token{Kind: pgstmt.Word, Text: "by"}:
			if prev.Kind == pgstmt.Word && (prev.Text == "order" || prev.Text == "group") {
				targets = i < 2 || t[i-2] != (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
					t[i-2] != (pgstmt.Token{Kind: pgstmt.Word, Text: "as"})
			}
		default:
			if tok.Kind == pgstmt.Word {
				switch tok.Text {
				case "from", "into", "table", "join", "using", "only", "where", "group", "having",
					"window", "order", "limit", "offset", "fetch", "for", "union", "intersect", "except":
					targets = false
				}
			}
		}
		prev = tok
	}
	return false
}

func startsSelectList(before []pgstmt.Token) bool {
	if len(before) == 0 {
		return true
	}
	prev := before[len(before)-1]
	if prev.Kind == pgstmt.Symbol {
		return prev.Text == "(" || prev.Text == ")" || prev.Text == ";"
	}
	if len(before) >= 2 && prev.Kind == pgstmt.Word && (prev.Text == "all" || prev.Text == "distinct") {
		prev = before[len(before)-2]
	}
	return prev.Kind == pgstmt.Word && (prev.Text == "union" || prev.Text == "intersect" || prev.Text == "except")
}

func setsAccessMode(options []pgstmt.Token) bool {
	for i, tok := range options {
		if tok == (pgstmt.Token{Kind: pgstmt.Symbol, Text: ";"}) {
			break
		}
		if tok == (pgstmt.Token{Kind: pgstmt.Word, Text: "read"}) && i+1 < len(options) &&
			options[i+1].Kind == pgstmt.Word && (options[i+1].Text == "only" || options[i+1].Text == "write") {
			return true
		}
	}
	return false
}

func hasSetModifier(args []pgstmt.Token) bool {
	if len(args) < 2 || args[1].Kind != pgstmt.Word && args[1].Kind != pgstmt.Quoted {
		return false
	}
	switch args[0] {
	case pgstmt.Token{Kind: pgstmt.Word, Text: "local"}:
		return true
	case pgstmt.Token{Kind: pgstmt.Word, Text: "session"}:
		return args[1] != (pgstmt.Token{Kind: pgstmt.Word, Text: "authorization"})
	}
	return false
}

func collectDottedName(t []pgstmt.Token, start int) (string, int) {
	if start >= len(t) {
		return "", start
	}
	name := tokenLower(t[start])
	j := start + 1
	for j < len(t) {
		if t[j] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) {
			if j+1 < len(t) {
				name += "." + tokenLower(t[j+1])
				j += 2
				continue
			}
			name += "."
			j++
			break
		}
		if t[j].Kind == pgstmt.Number && strings.HasPrefix(t[j].Text, ".") {
			name += t[j].Text
			j++
			continue
		}
		break
	}
	return name, j
}

func protectedVariable(prefixes []string, name string) bool {
	name = asciiLowerFast(name)
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func settingsRelation(t []pgstmt.Token, j int) bool {
	name := func(k int) string {
		if k < len(t) && (t[k].Kind == pgstmt.Word || t[k].Kind == pgstmt.Quoted) {
			return t[k].Text
		}
		return ""
	}
	if j < len(t) && t[j] == (pgstmt.Token{Kind: pgstmt.Word, Text: "only"}) {
		j++
	}
	if name(j) != "" && j+3 < len(t) && t[j+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) &&
		name(j+2) == "pg_catalog" && t[j+3] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) {
		j += 4
	} else if name(j) == "pg_catalog" && j+1 < len(t) && t[j+1] == (pgstmt.Token{Kind: pgstmt.Symbol, Text: "."}) {
		j += 2
	}
	return name(j) == "pg_settings"
}
