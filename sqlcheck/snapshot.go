package sqlcheck

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/0xJean/tabula"
	"github.com/0xJean/tabula/internal/pgstmt"
)

const (
	queryHeader   = "-- tabula:statement-queries "
	lexicalHeader = "-- tabula:statement-terminators lexical"
)

type snapshotQueries struct {
	Definition string
	Statements map[string]string
	Shapes     map[string]tabula.StatementShape `json:",omitempty"`
}

func writeQueryHeader(b *strings.Builder, d tabula.Definition) {
	data, _ := json.Marshal(snapshotQueries{Definition: d.Name, Statements: d.StatementQueries, Shapes: d.StatementShapes})
	b.WriteString(queryHeader)
	b.Write(data)
	b.WriteByte('\n')
}

func ParseSnapshot(content string) ([]tabula.Definition, error) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	queries := make(map[string]snapshotQueries)
	var (
		defs     []tabula.Definition
		curDef   *tabula.Definition
		curKey   string
		sqlLines []string
		closed   bool
		lexical  bool
	)
	flushStmt := func() error {
		if curKey == "" {
			return nil
		}
		if curDef == nil {
			return fmt.Errorf("sqlcheck.ParseSnapshot: statement %q before any table header", curKey)
		}
		raw := strings.TrimSpace(strings.Join(sqlLines, "\n"))
		tokens, complete := pgstmt.LexInto(make([]pgstmt.Token, 0, 8), raw, false)
		if tokens != nil && !complete {
			return fmt.Errorf("sqlcheck.ParseSnapshot: statement %s.%s has an unterminated literal, quoted identifier or block comment", curDef.Name, curKey)
		}
		if lexical && tokens != nil && len(tokens) == 0 {
			return fmt.Errorf("sqlcheck.ParseSnapshot: empty SQL for %s.%s", curDef.Name, curKey)
		}
		raw = strings.TrimSuffix(raw, ";")
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return fmt.Errorf("sqlcheck.ParseSnapshot: empty SQL for %s.%s", curDef.Name, curKey)
		}
		if _, dup := curDef.Statements[curKey]; dup {
			return fmt.Errorf("sqlcheck.ParseSnapshot: duplicate statement %s.%s", curDef.Name, curKey)
		}
		curDef.Statements[curKey] = raw
		curKey = ""
		sqlLines = nil
		closed = false
		return nil
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if curKey != "" && len(sqlLines) > 0 {
				sqlLines = append(sqlLines, line)
			}
			continue
		}
		if lexical && isCommentLine(trimmed) && curKey != "" && !closed {
			sqlLines = append(sqlLines, line)
			closed = strings.Contains(line, ";") && statementTerminated(strings.Join(sqlLines, "\n"))
			continue
		}
		if isCommentLine(trimmed) {
			comment := strings.TrimSpace(strings.TrimPrefix(trimmed, "--"))
			if err := flushStmt(); err != nil {
				return nil, err
			}
			if (!lexical && isTableHeader(lines, i)) || (lexical && isLexicalTableHeader(lines, i)) {
				owners, recorded := queries[comment]
				if recorded && owners.Statements == nil {
					return nil, fmt.Errorf("sqlcheck.ParseSnapshot: ambiguous query ownership for duplicate definition %q", comment)
				}
				defs = append(defs, tabula.Definition{
					Name:             comment,
					Statements:       map[string]string{},
					StatementQueries: owners.Statements,
					StatementShapes:  owners.Shapes,
				})
				if recorded {
					queries[comment] = snapshotQueries{}
				}
				curDef = &defs[len(defs)-1]
				continue
			}
			if curDef == nil {
				if trimmed == lexicalHeader {
					lexical = true
					continue
				}
				if data, ok := strings.CutPrefix(trimmed, queryHeader); ok {
					var h snapshotQueries
					if err := json.Unmarshal([]byte(data), &h); err != nil {
						return nil, fmt.Errorf("sqlcheck.ParseSnapshot: query header at line %d: %w", i+1, err)
					}
					if h.Definition == "" || len(h.Statements) == 0 || queries[h.Definition].Statements != nil {
						return nil, fmt.Errorf("sqlcheck.ParseSnapshot: invalid or duplicate query header at line %d", i+1)
					}
					queries[h.Definition] = h
				}
				continue
			}
			if lexical && comment == "" {
				return nil, fmt.Errorf("sqlcheck.ParseSnapshot: empty statement key at line %d", i+1)
			}
			curKey = comment
			continue
		}
		if curDef == nil || curKey == "" {
			return nil, fmt.Errorf("sqlcheck.ParseSnapshot: unexpected SQL at line %d without table/key header", i+1)
		}
		sqlLines = append(sqlLines, line)
		closed = strings.Contains(line, ";") && statementTerminated(strings.Join(sqlLines, "\n"))
	}
	if err := flushStmt(); err != nil {
		return nil, err
	}
	for _, def := range defs {
		for key := range def.StatementShapes {
			if def.StatementQueries[key] == "" || def.Statements[key] == "" {
				return nil, fmt.Errorf("sqlcheck.ParseSnapshot: typed shape %q lacks SQL or ownership in %q", key, def.Name)
			}
		}
	}
	for _, h := range queries {
		if len(h.Shapes) != 0 {
			return nil, fmt.Errorf("sqlcheck.ParseSnapshot: missing definition for typed shape header %q", h.Definition)
		}
	}
	return defs, nil
}

func isCommentLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "-- ") || trimmed == "--"
}

func isTableHeader(lines []string, i int) bool {
	if i+2 >= len(lines) {
		return false
	}
	next := strings.TrimSpace(lines[i+1])
	if !isCommentLine(next) {
		return false
	}
	for j := i + 2; j < len(lines); j++ {
		after := strings.TrimSpace(lines[j])
		if after == "" {
			continue
		}
		return !isCommentLine(after)
	}
	return false
}

func isLexicalTableHeader(lines []string, i int) bool {
	if i > 0 && strings.TrimSpace(lines[i-1]) != "" {
		return false
	}
	if i+1 >= len(lines) || !isCommentLine(strings.TrimSpace(lines[i+1])) {
		return false
	}
	for _, line := range lines[i+2:] {
		if strings.TrimSpace(line) != "" {
			return true
		}
	}
	return false
}

func statementTerminated(text string) bool {
	tokens, complete := pgstmt.LexInto(make([]pgstmt.Token, 0, 8), text, false)
	if tokens == nil {
		return strings.HasSuffix(strings.TrimSpace(text), ";")
	}
	if len(tokens) == 0 {
		return false
	}
	last := tokens[len(tokens)-1]
	return complete && last.Kind == pgstmt.Symbol && last.Text == ";"
}

func needsLexicalTerminators(defs []tabula.Definition) bool {
	for _, d := range defs {
		for _, query := range d.Statements {
			for line := range strings.SplitSeq(query, "\n") {
				if isCommentLine(strings.TrimSpace(line)) {
					return true
				}
			}
		}
	}
	return false
}

func statementTerminator(query string, lexical bool) string {
	if !lexical || statementTerminated(query+";") {
		return ";\n"
	}
	return "\n;\n"
}
