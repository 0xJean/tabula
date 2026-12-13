package sqlcheck

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"

	"github.com/0xJean/tabula"
)

const (
	snapshotHeader = "--tabula:snapshot 2\n"
	queryHeader    = "-- tabula:statement-queries "
	linesHeader    = "--tabula:statement-lines "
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
	content = strings.ReplaceAll(content, "\r\n", "\n")
	versioned := strings.HasPrefix(content, snapshotHeader)
	lines := strings.Split(content, "\n")
	queries := make(map[string]snapshotQueries)
	var (
		defs     []tabula.Definition
		curDef   *tabula.Definition
		curKey   string
		sqlLines []string
	)
	flushStmt := func(raw string) error {
		if curKey == "" {
			return nil
		}
		if curDef == nil {
			return fmt.Errorf("sqlcheck.ParseSnapshot: statement %q before any table header", curKey)
		}
		raw = strings.TrimSuffix(strings.TrimSpace(raw), ";")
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
		return nil
	}

	start := 0
	if versioned {
		start = 1
	}
	for i := start; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if curKey != "" && len(sqlLines) > 0 {
				sqlLines = append(sqlLines, line)
			}
			continue
		}
		if isCommentLine(trimmed) {
			comment := strings.TrimSpace(strings.TrimPrefix(trimmed, "--"))
			if err := flushStmt(strings.Join(sqlLines, "\n")); err != nil {
				return nil, err
			}
			if isTableHeader(lines, i, versioned) {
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
			curKey = comment
			if versioned {
				if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], linesHeader) {
					return nil, fmt.Errorf("sqlcheck.ParseSnapshot: missing statement line count at line %d", i+2)
				}
				body, n := countedStatement(lines[i+2:], lines[i+1])
				if n == 0 || curKey == "" {
					return nil, fmt.Errorf("sqlcheck.ParseSnapshot: invalid statement line count or checksum at line %d", i+2)
				}
				i += 1 + n
				if err := flushStmt(body); err != nil {
					return nil, err
				}
			}
			continue
		}
		if curDef == nil || curKey == "" {
			return nil, fmt.Errorf("sqlcheck.ParseSnapshot: unexpected SQL at line %d without table/key header", i+1)
		}
		sqlLines = append(sqlLines, line)
	}
	if err := flushStmt(strings.Join(sqlLines, "\n")); err != nil {
		return nil, err
	}
	if versioned && len(defs) == 0 {
		return nil, fmt.Errorf("sqlcheck.ParseSnapshot: missing definitions in versioned snapshot")
	}
	for _, def := range defs {
		if versioned && len(def.Statements) == 0 {
			return nil, fmt.Errorf("sqlcheck.ParseSnapshot: missing statements for %q", def.Name)
		}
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

func isTableHeader(lines []string, i int, versioned bool) bool {
	if versioned {
		return i > 0 && strings.TrimSpace(lines[i-1]) == ""
	}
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

func needsStatementBoundaries(d tabula.Definition) bool {
	for _, query := range d.Statements {
		if !strings.Contains(query, "--") {
			continue
		}
		for line := range strings.SplitSeq(query, "\n") {
			if isCommentLine(strings.TrimSpace(line)) {
				return true
			}
		}
	}
	return false
}

func statementHeader(query string) string {
	return fmt.Sprintf("%s%d checksum:%08x", linesHeader, strings.Count(query, "\n")+1, crc32.ChecksumIEEE([]byte(query)))
}

func countedStatement(lines []string, header string) (string, int) {
	count, _, _ := strings.Cut(strings.TrimPrefix(header, linesHeader), " ")
	n, err := strconv.Atoi(count)
	if err != nil || n < 1 || n > len(lines) || !strings.HasSuffix(lines[n-1], ";") {
		return "", 0
	}
	body := strings.Join(lines[:n], "\n")
	if header != statementHeader(strings.TrimSuffix(body, ";")) {
		return "", 0
	}
	return body, n
}
