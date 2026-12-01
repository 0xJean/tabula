package pgstmt

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// Param marks a PostgreSQL positional parameter placeholder such as $1.
	Param byte = '$'
	// Comment marks a PostgreSQL line (--...) or block (/*...*/) comment.
	Comment byte = 'c'
	// NamedParam marks a named parameter placeholder such as @id.
	NamedParam byte = '@'
)

// Span is a source-indexed lexical token or comment from ScanFragment or ScanNamed.
type Span struct {
	Kind     byte
	Text     string
	Start    int
	End      int
	ParamNum int
}

type spanMode uint8

const (
	modeFragment spanMode = iota
	modeNamedStmt
	modeNamedFragment
)

// ScanFragment tokenizes a SQL fragment while preserving exact source offsets,
// comments and string/identifier/dollar-quote boundaries. It rejects
// unterminated strings, identifiers, dollar-quotes or block comments,
// statement separators, unbalanced parentheses, invalid $0/overflow parameter
// slots, and trailing line comments without a terminating newline.
func ScanFragment(q string) ([]Span, error) {
	return scanSpans(q, modeFragment)
}

// ScanNamed tokenizes PostgreSQL SQL containing @ident named parameters while
// preserving exact source offsets, comments, and string/identifier/dollar-quote
// boundaries. It rejects raw $1 positional placeholders, NUL bytes, invalid
// UTF-8, unterminated strings/identifiers/dollar-quotes/block-comments,
// backslash-quote ambiguity in ordinary strings, unbalanced parentheses, and
// multi-statement separators. When fragment is true, semicolons and trailing
// line comments without a terminating newline are also rejected.
func ScanNamed(q string, fragment bool) ([]Span, error) {
	if fragment {
		return scanSpans(q, modeNamedFragment)
	}
	return scanSpans(q, modeNamedStmt)
}

func scanSpans(q string, mode spanMode) ([]Span, error) {
	named := mode != modeFragment
	fragment := mode != modeNamedStmt
	if named && (strings.IndexByte(q, 0) >= 0 || !utf8.ValidString(q)) {
		return nil, errors.New("SQL must be valid UTF-8 without NUL bytes")
	}
	out := make([]Span, 0, len(q)/4+4)
	parenDepth := 0
	seenSemi := false
	hasCode := false
	n := len(q)

	for i := 0; i < n; {
		start := i
		c := q[i]
		if isSpace(c) {
			i++
			continue
		}
		if c == '-' && i+1 < n && q[i+1] == '-' {
			i += 2
			for i < n && q[i] != '\n' && q[i] != '\r' {
				i++
			}
			if fragment && i == n {
				return nil, errors.New("trailing line comment without newline")
			}
			out = append(out, Span{Kind: Comment, Text: q[start:i], Start: start, End: i})
			continue
		}
		if c == '/' && i+1 < n && q[i+1] == '*' {
			next, ok := scanBlockComment(q, start)
			if !ok {
				return nil, errors.New("unterminated block comment")
			}
			out = append(out, Span{Kind: Comment, Text: q[start:next], Start: start, End: next})
			i = next
			continue
		}
		if c == ';' {
			if fragment {
				if named {
					return nil, errors.New("statement separator ';' is not allowed")
				}
				return nil, errors.New("statement separator ';' is not allowed in SQL fragment")
			}
			if seenSemi || !hasCode || parenDepth != 0 {
				return nil, errors.New("statement separator ';' is not allowed")
			}
			seenSemi = true
			i++
			out = append(out, Span{Kind: Symbol, Text: ";", Start: start, End: i})
			continue
		}
		if seenSemi {
			return nil, errors.New("multiple SQL statements are not allowed")
		}
		hasCode = true

		if c == '"' || c == '\'' || ((c == 'e' || c == 'E') && i+1 < n && q[i+1] == '\'') {
			kind, _, next, closed, err := scanQuoted(q, start, named, false)
			if err != nil {
				return nil, err
			}
			if !closed {
				return nil, errUnterminatedString
			}
			out = append(out, Span{Kind: kind, Text: q[start:next], Start: start, End: next})
			i = next
			continue
		}
		if c == '$' {
			if _, _, next, matched, closed := scanDollarQuote(q, start); matched {
				if !closed {
					return nil, errors.New("unterminated dollar-quoted string")
				}
				out = append(out, Span{Kind: Literal, Text: q[start:next], Start: start, End: next})
				i = next
				continue
			}
			i++
			if i < n && digit(q[i]) {
				for i < n && digit(q[i]) {
					i++
				}
				if named {
					return nil, fmt.Errorf("positional parameter %s is not allowed; use @name", q[start:i])
				}
				num, err := strconv.Atoi(q[start+1 : i])
				if err != nil || num <= 0 || num > 65535 {
					return nil, fmt.Errorf("invalid parameter placeholder %s", q[start:i])
				}
				out = append(out, Span{Kind: Param, Text: q[start:i], Start: start, End: i, ParamNum: num})
				continue
			}
			out = append(out, Span{Kind: Symbol, Text: "$", Start: start, End: i})
			continue
		}
		if named && c == '@' {
			i++
			if isNamedParamBefore(q, start) && i < n && asciiIdentStart(q[i]) {
				end := i + 1
				for end < n && asciiIdentPart(q[end]) {
					end++
				}
				if isNamedParamAfter(q, end) {
					out = append(out, Span{Kind: NamedParam, Text: q[i:end], Start: start, End: end})
					i = end
					continue
				}
			}
			out = append(out, Span{Kind: Symbol, Text: "@", Start: start, End: i})
			continue
		}
		if (c == 'u' || c == 'U') && i+2 < n && q[i+1] == '&' && q[i+2] == '"' {
			out = append(out, Span{Kind: Symbol, Text: q[start : start+2], Start: start, End: start + 2})
			i += 2
			continue
		}
		if identStart(c) {
			i++
			for i < n && identPart(q[i]) {
				i++
			}
			out = append(out, Span{Kind: Word, Text: foldASCIIWord(q[start:i]), Start: start, End: i})
			continue
		}
		i++
		switch c {
		case '(':
			parenDepth++
		case ')':
			parenDepth--
			if parenDepth < 0 {
				return nil, errors.New("unbalanced closing parenthesis")
			}
		}
		out = append(out, Span{Kind: Symbol, Text: q[start:i], Start: start, End: i})
	}
	if parenDepth != 0 {
		return nil, errors.New("unbalanced opening parenthesis")
	}
	if named && !hasCode {
		return nil, errors.New("SQL statement is empty")
	}
	return out, nil
}

// isNamedParamBefore reports whether the byte immediately preceding '@' is a
// valid named-parameter boundary. It excludes '<' (preserving '<@'), '@'
// (preserving '@@'), '.', '::', quotes, closing delimiters, and identifier or
// digit characters (preserving non-boundary '@' such as email@domain).
func isNamedParamBefore(q string, pos int) bool {
	if pos == 0 {
		return true
	}
	switch q[pos-1] {
	case ' ', '\t', '\r', '\n', '\f', '\v',
		'(', '[', ',', '=', '>', '+', '-', '*', '/', '%', '!', '~', '|', '&', '^', '?':
		return true
	case ':':
		return pos < 2 || q[pos-2] != ':'
	default:
		return false
	}
}

func isNamedParamAfter(q string, end int) bool {
	if end >= len(q) {
		return true
	}
	next := q[end]
	return next != '@' && next != '$' && next < utf8.RuneSelf
}

func asciiIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func asciiIdentPart(c byte) bool {
	return asciiIdentStart(c) || digit(c)
}

// ValidNamedParam reports whether name is a valid ASCII named parameter identifier.
func ValidNamedParam(name string) bool {
	if name == "" || !asciiIdentStart(name[0]) {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !asciiIdentPart(name[i]) {
			return false
		}
	}
	return true
}

// RewriteParams replaces each Param span in q using remap while preserving all
// other source bytes verbatim.
func RewriteParams(q string, spans []Span, remap func(slot int) (int, error)) (string, error) {
	var b strings.Builder
	b.Grow(len(q) + 16)
	cursor := 0
	for _, sp := range spans {
		if sp.Kind != Param {
			continue
		}
		target, err := remap(sp.ParamNum)
		if err != nil {
			return "", err
		}
		b.WriteString(q[cursor:sp.Start])
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(target))
		cursor = sp.End
	}
	b.WriteString(q[cursor:])
	return b.String(), nil
}

// RewriteNamed replaces each NamedParam span in q with $N returned by slotOf,
// strips an optional trailing top-level semicolon, and preserves all other
// source bytes verbatim.
func RewriteNamed(q string, spans []Span, slotOf func(name string) (int, error)) (string, error) {
	var b strings.Builder
	b.Grow(len(q) + 16)
	cursor := 0
	for _, sp := range spans {
		switch {
		case sp.Kind == NamedParam:
			slot, err := slotOf(sp.Text)
			if err != nil {
				return "", err
			}
			if slot <= 0 || slot > 65535 {
				return "", fmt.Errorf("invalid parameter slot $%d for @%s", slot, sp.Text)
			}
			b.WriteString(q[cursor:sp.Start])
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(slot))
			cursor = sp.End
		case sp.Kind == Symbol && sp.Text == ";":
			b.WriteString(q[cursor:sp.Start])
			cursor = sp.End
		}
	}
	b.WriteString(q[cursor:])
	return b.String(), nil
}

// RewriteNamedSQL scans q and rewrites @name placeholders into dense $1..$n
// slots in first-occurrence order, reusing the same slot for repeated names.
func RewriteNamedSQL(q string, fragment bool) (string, []string, error) {
	spans, err := ScanNamed(q, fragment)
	if err != nil {
		return "", nil, err
	}
	slots := make(map[string]int)
	var order []string
	rewritten, err := RewriteNamed(q, spans, func(name string) (int, error) {
		if n, ok := slots[name]; ok {
			return n, nil
		}
		order = append(order, name)
		n := len(order)
		slots[name] = n
		return n, nil
	})
	if err != nil {
		return "", nil, err
	}
	return rewritten, order, nil
}
