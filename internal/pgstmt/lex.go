package pgstmt

import (
	"errors"
	"strings"
	"unicode/utf8"
)

type Token struct {
	Kind byte
	Text string
}

const (
	Word    byte = 'w'
	Quoted  byte = 'i'
	Literal byte = 's'
	Number  byte = 'n'
	Symbol  byte = 'p'
)

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func identStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= utf8.RuneSelf
}

func identPart(c byte) bool {
	return identStart(c) || digit(c) || c == '$'
}

func digit(c byte) bool { return c >= '0' && c <= '9' }

var upperSQLKeywords = map[string]string{
	"SELECT": "select", "FROM": "from", "WHERE": "where", "AND": "and", "OR": "or",
	"AS": "as", "IS": "is", "NOT": "not", "NULL": "null", "IN": "in", "ON": "on",
	"BY": "by", "ORDER": "order", "GROUP": "group", "LIMIT": "limit", "OFFSET": "offset",
	"DESC": "desc", "ASC": "asc", "JOIN": "join", "LEFT": "left", "INNER": "inner",
	"RIGHT": "right", "OUTER": "outer", "CROSS": "cross", "SET": "set", "INTO": "into",
	"VALUES": "values", "INSERT": "insert", "UPDATE": "update", "DELETE": "delete",
	"WITH": "with", "RETURNING": "returning", "FOR": "for", "CASE": "case", "WHEN": "when",
	"THEN": "then", "ELSE": "else", "END": "end", "TRUE": "true", "FALSE": "false",
	"DISTINCT": "distinct", "HAVING": "having", "UNION": "union", "ALL": "all",
	"EXISTS": "exists", "BETWEEN": "between", "LIKE": "like", "ILIKE": "ilike",
	"COUNT": "count", "COALESCE": "coalesce", "ROLE": "role", "LOCAL": "local",
	"SESSION": "session", "RESET": "reset", "COMMIT": "commit", "ROLLBACK": "rollback",
	"DO": "do", "DISCARD": "discard", "SHOW": "show", "TABLE": "table", "MERGE": "merge",
	"CONFLICT": "conflict", "NOTHING": "nothing", "EXCLUDED": "excluded",
	"DEFAULT": "default", "ONLY": "only", "NULLS": "nulls", "FIRST": "first", "LAST": "last",
}

func foldASCIIWord(s string) string {
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			if kw, ok := upperSQLKeywords[s]; ok {
				return kw
			}
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

func scanBlockComment(q string, start int) (int, bool) {
	i := start + 2
	depth := 1
	n := len(q)
	for i < n && depth > 0 {
		c := q[i]
		if c == '/' && i+1 < n && q[i+1] == '*' {
			depth++
			i += 2
		} else if c == '*' && i+1 < n && q[i+1] == '/' {
			depth--
			i += 2
		} else {
			i++
		}
	}
	return i, depth == 0
}

func scanDollarQuote(q string, start int) (bodyStart, bodyEnd, end int, matched, closed bool) {
	n := len(q)
	p := start + 1
	if p < n && identStart(q[p]) {
		for p < n && (identStart(q[p]) || digit(q[p])) {
			p++
		}
	}
	if p >= n || q[p] != '$' {
		return 0, 0, 0, false, false
	}
	delim := q[start : p+1]
	bodyStart = p + 1
	idx := strings.Index(q[bodyStart:], delim)
	if idx < 0 {
		return bodyStart, n, n, true, false
	}
	bodyEnd = bodyStart + idx
	return bodyStart, bodyEnd, bodyEnd + len(delim), true, true
}

var (
	errUnterminatedEscape = errors.New("unterminated escape string literal")
	errAmbiguousBackslash = errors.New("ambiguous backslash before quote in string literal; use E'...' or a parameter")
	errUnterminatedQuoted = errors.New("unterminated quoted identifier")
	errUnterminatedString = errors.New("unterminated string literal")
)

func isHexDigit(c byte) bool {
	return digit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func scanBaseDigits(q string, start int, pred func(byte) bool) (int, bool) {
	n := len(q)
	i := start
	if i < n && q[i] == '_' {
		i++
	}
	if i >= n || !pred(q[i]) {
		return start, false
	}
	i++
	for i < n {
		if pred(q[i]) {
			i++
			continue
		}
		if q[i] == '_' && i+1 < n && pred(q[i+1]) {
			i += 2
			continue
		}
		break
	}
	return i, true
}

func scanDecDigits(q string, start int) int {
	n := len(q)
	i := start
	for i < n {
		if digit(q[i]) {
			i++
			continue
		}
		if q[i] == '_' && i+1 < n && digit(q[i+1]) {
			i += 2
			continue
		}
		break
	}
	return i
}

func scanNumber(q string, start int) (int, bool) {
	n := len(q)
	c := q[start]
	if c == '.' {
		if start+1 >= n || !digit(q[start+1]) {
			return start, false
		}
		i := scanDecDigits(q, start+1)
		return scanExponent(q, i), true
	}
	if !digit(c) {
		return start, false
	}
	if c == '0' && start+2 <= n {
		if start+1 < n {
			switch q[start+1] {
			case 'x', 'X':
				if end, ok := scanBaseDigits(q, start+2, isHexDigit); ok {
					return end, true
				}
			case 'o', 'O':
				if end, ok := scanBaseDigits(q, start+2, func(b byte) bool { return b >= '0' && b <= '7' }); ok {
					return end, true
				}
			case 'b', 'B':
				if end, ok := scanBaseDigits(q, start+2, func(b byte) bool { return b == '0' || b == '1' }); ok {
					return end, true
				}
			}
		}
	}
	i := scanDecDigits(q, start)
	if i < n && q[i] == '.' && (i+1 >= n || q[i+1] != '.') {
		i++
		if i < n && digit(q[i]) {
			i = scanDecDigits(q, i)
		}
	}
	return scanExponent(q, i), true
}

func scanExponent(q string, pos int) int {
	n := len(q)
	if pos >= n || (q[pos] != 'e' && q[pos] != 'E') {
		return pos
	}
	i := pos + 1
	if i < n && (q[i] == '+' || q[i] == '-') {
		i++
	}
	if i >= n || !digit(q[i]) {
		return pos
	}
	return scanDecDigits(q, i)
}

func scanQuoted(q string, start int, portable, decode, forceEscape bool) (kind byte, text string, end int, closed bool, err error) {
	n := len(q)
	c := q[start]
	i := start + 1
	escape := forceEscape || c == 'e' || c == 'E'
	kind = Literal
	switch c {
	case 'e', 'E':
		c = '\''
		i++
	case '"':
		kind = Quoted
	}
	bodyStart := i
	var b strings.Builder
	needCopy := false
	for i < n {
		ch := q[i]
		i++
		if escape && ch == '\\' {
			if i >= n {
				if decode {
					if needCopy {
						b.WriteByte(ch)
						text = b.String()
					} else {
						text = q[bodyStart:i]
					}
				}
				return kind, text, i, false, errUnterminatedEscape
			}
			if decode && needCopy {
				b.WriteByte(ch)
				b.WriteByte(q[i])
			}
			i++
			continue
		}
		if portable && c == '\'' && !escape && ch == '\\' {
			startSlash := i - 1
			for i < n && q[i] == '\\' {
				i++
			}
			if i < n && q[i] == '\'' && (i-startSlash)%2 != 0 {
				return kind, "", i, false, errAmbiguousBackslash
			}
			if decode && needCopy {
				b.WriteString(q[startSlash:i])
			}
			continue
		}
		if ch == c {
			if i < n && q[i] == c {
				if decode {
					if !needCopy {
						b.Grow(n - bodyStart)
						b.WriteString(q[bodyStart : i-1])
						needCopy = true
					}
					b.WriteByte(ch)
				}
				i++
				continue
			}
			if decode {
				if needCopy {
					text = b.String()
				} else {
					text = q[bodyStart : i-1]
				}
			}
			return kind, text, i, true, nil
		}
		if decode && needCopy {
			b.WriteByte(ch)
		}
	}
	if decode {
		if needCopy {
			text = b.String()
		} else {
			text = q[bodyStart:i]
		}
	}
	if kind == Quoted {
		return kind, text, i, false, errUnterminatedQuoted
	}
	return kind, text, i, false, errUnterminatedString
}

func Lex(q string) []Token {
	tokens, _ := LexInto(make([]Token, 0, len(q)/4+4), q, false)
	return tokens
}

func LexInto(dst []Token, q string, portable bool) ([]Token, bool) {
	out := dst
	complete := true
	prevEscape := false
	sawNewline := false
	n := len(q)
	for i := 0; i < n; {
		start := i
		c := q[i]
		if isSpace(c) {
			if prevEscape && (c == '\n' || c == '\r') {
				sawNewline = true
			}
			i++
			continue
		}
		if c == '-' && i+1 < n && q[i+1] == '-' {
			i += 2
			for i < n && q[i] != '\n' && q[i] != '\r' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && q[i+1] == '*' {
			var ok bool
			i, ok = scanBlockComment(q, start)
			if prevEscape && strings.ContainsAny(q[start:i], "\n\r") {
				sawNewline = true
			}
			complete = complete && ok
			continue
		}
		if c == '"' || c == '\'' || ((c == 'e' || c == 'E') && i+1 < n && q[i+1] == '\'') {
			forceEscape := c == '\'' && prevEscape && sawNewline
			isEscape := forceEscape || c == 'e' || c == 'E'
			kind, text, next, closed, err := scanQuoted(q, start, portable, true, forceEscape)
			if errors.Is(err, errAmbiguousBackslash) {
				return nil, false
			}
			complete = complete && closed
			out = append(out, Token{kind, text})
			i = next
			prevEscape = isEscape && closed
			sawNewline = false
			continue
		}
		prevEscape = false
		sawNewline = false
		if c == '$' {
			if bodyStart, bodyEnd, next, matched, closed := scanDollarQuote(q, start); matched {
				complete = complete && closed
				out = append(out, Token{Literal, q[bodyStart:bodyEnd]})
				i = next
				continue
			}
			i++
			for i < n && digit(q[i]) {
				i++
			}
			out = append(out, Token{Symbol, q[start:i]})
			continue
		}
		if (c == 'u' || c == 'U') && i+2 < n && q[i+1] == '&' && q[i+2] == '"' {
			out = append(out, Token{Symbol, "u&"})
			i += 2
			continue
		}
		if identStart(c) {
			i++
			for i < n && identPart(q[i]) {
				i++
			}
			out = append(out, Token{Word, foldASCIIWord(q[start:i])})
			continue
		}
		if c == '.' && i+1 < n && q[i+1] == '.' {
			out = append(out, Token{Symbol, "."}, Token{Symbol, "."})
			i += 2
			continue
		}
		if end, ok := scanNumber(q, start); ok {
			out = append(out, Token{Number, q[start:end]})
			i = end
			continue
		}
		i++
		out = append(out, Token{Symbol, q[start:i]})
	}
	return out, complete
}

func DML(q string) ([]Token, bool) {
	return dataStatement(make([]Token, 0, len(q)/4+4), q, false)
}

func SingleDML(q string) ([]Token, bool) {
	return dataStatement(make([]Token, 0, len(q)/4+4), q, true)
}

func SingleDMLInto(dst []Token, q string) ([]Token, bool) {
	return dataStatement(dst, q, true)
}

func dataStatement(dst []Token, q string, portable bool) ([]Token, bool) {
	if strings.IndexByte(q, 0) >= 0 || !utf8.ValidString(q) {
		return nil, false
	}
	t, ok := LexInto(dst, q, portable)
	if !ok {
		return nil, false
	}
	if len(t) > 0 && t[len(t)-1] == (Token{Symbol, ";"}) {
		t = t[:len(t)-1]
	}
	head := 0
	for head < len(t) && t[head] == (Token{Symbol, "("}) {
		head++
	}
	if head == len(t) || t[head].Kind != Word {
		return nil, false
	}
	switch t[head].Text {
	case "select", "values", "table", "insert", "update", "delete", "merge", "with":
	default:
		return nil, false
	}
	depth := 0
	for _, tok := range t {
		if tok.Kind != Symbol {
			continue
		}
		switch tok.Text {
		case ";":
			return nil, false
		case "(":
			depth++
		case ")":
			depth--
			if depth < 0 {
				return nil, false
			}
		}
	}
	if depth != 0 {
		return nil, false
	}
	return t, true
}
