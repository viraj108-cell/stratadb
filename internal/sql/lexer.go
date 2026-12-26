package sql

import (
	"fmt"
	"strings"
)

type tokKind int

const (
	tEOF tokKind = iota
	tIdent
	tKeyword
	tNumber
	tString
	tBlob
	tOp
	tParam
)

type token struct {
	kind tokKind
	text string // keywords upper-cased; identifiers as written (unquoted)
	pos  int
}

var keywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`ALL AND AS ASC BEGIN BETWEEN BY CASE CAST COLLATE COMMIT CREATE CROSS
	DEFAULT DELETE DESC DISTINCT DROP ELSE END ESCAPE EXCEPT EXISTS FROM GLOB GROUP HAVING IF IN INDEX
	INNER INSERT INTERSECT INTO IS ISNULL JOIN KEY LEFT LIKE LIMIT NATURAL NOT NOTNULL NULL OFFSET ON OR ORDER
	OUTER PRIMARY REPLACE ROLLBACK SELECT SET TABLE THEN TRANSACTION UNION UNIQUE UPDATE USING VALUES VIEW
	WHEN WHERE IGNORE ABORT FAIL CONFLICT TEMP TEMPORARY REINDEX AUTOINCREMENT`) {
		keywords[k] = true
	}
}

func lex(src string) ([]token, error) {
	var toks []token
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
		case c == '-' && i+1 < len(src) && src[i+1] == '-':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				i = len(src)
			} else {
				i += end + 4
			}
		case isIdentStart(c):
			j := i
			for j < len(src) && isIdentChar(src[j]) {
				j++
			}
			w := src[i:j]
			if (w == "x" || w == "X") && j < len(src) && src[j] == '\'' {
				end := strings.IndexByte(src[j+1:], '\'')
				if end < 0 {
					return nil, fmt.Errorf("unterminated blob literal")
				}
				toks = append(toks, token{tBlob, src[j+1 : j+1+end], i})
				i = j + 2 + end
				continue
			}
			if keywords[strings.ToUpper(w)] {
				toks = append(toks, token{tKeyword, strings.ToUpper(w), i})
			} else {
				toks = append(toks, token{tIdent, w, i})
			}
			i = j
		case c >= '0' && c <= '9' || (c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9'):
			j := i
			if c == '0' && j+1 < len(src) && (src[j+1] == 'x' || src[j+1] == 'X') {
				j += 2
				for j < len(src) && strings.IndexByte("0123456789abcdefABCDEF", src[j]) >= 0 {
					j++
				}
			} else {
				for j < len(src) && src[j] >= '0' && src[j] <= '9' {
					j++
				}
				if j < len(src) && src[j] == '.' {
					j++
					for j < len(src) && src[j] >= '0' && src[j] <= '9' {
						j++
					}
				}
				if j < len(src) && (src[j] == 'e' || src[j] == 'E') {
					k := j + 1
					if k < len(src) && (src[k] == '+' || src[k] == '-') {
						k++
					}
					if k < len(src) && src[k] >= '0' && src[k] <= '9' {
						for k < len(src) && src[k] >= '0' && src[k] <= '9' {
							k++
						}
						j = k
					}
				}
			}
			toks = append(toks, token{tNumber, src[i:j], i})
			i = j
		case c == '\'':
			var sb strings.Builder
			j := i + 1
			for {
				if j >= len(src) {
					return nil, fmt.Errorf("unterminated string literal")
				}
				if src[j] == '\'' {
					if j+1 < len(src) && src[j+1] == '\'' {
						sb.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				sb.WriteByte(src[j])
				j++
			}
			toks = append(toks, token{tString, sb.String(), i})
			i = j + 1
		case c == '"' || c == '`' || c == '[':
			close := c
			if c == '[' {
				close = ']'
			}
			var sb strings.Builder
			j := i + 1
			for {
				if j >= len(src) {
					return nil, fmt.Errorf("unterminated quoted identifier")
				}
				if src[j] == close {
					if close != ']' && j+1 < len(src) && src[j+1] == close {
						sb.WriteByte(close)
						j += 2
						continue
					}
					break
				}
				sb.WriteByte(src[j])
				j++
			}
			toks = append(toks, token{tIdent, sb.String(), i})
			i = j + 1
		case c == '?':
			toks = append(toks, token{tParam, "?", i})
			i++
		default:
			ops := []string{"||", "<=", ">=", "==", "!=", "<>", "<<", ">>"}
			matched := false
			for _, op := range ops {
				if strings.HasPrefix(src[i:], op) {
					toks = append(toks, token{tOp, op, i})
					i += 2
					matched = true
					break
				}
			}
			if matched {
				continue
			}
			if strings.IndexByte("+-*/%<>=(),.;&|~", c) >= 0 {
				toks = append(toks, token{tOp, string(c), i})
				i++
				continue
			}
			return nil, fmt.Errorf("unexpected character %q at %d", c, i)
		}
	}
	toks = append(toks, token{tEOF, "", len(src)})
	return toks, nil
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}
