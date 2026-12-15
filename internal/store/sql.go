package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/duckdb/duckdb-go/v2"
)

type sqlTokenKind int

const (
	tokWord sqlTokenKind = iota
	tokSemicolon
	tokEquals
	tokOther
)

type sqlToken struct {
	kind  sqlTokenKind
	upper string
}

var allowedReadOnlyStart = map[string]bool{
	"SELECT":   true,
	"WITH":     true,
	"DESCRIBE": true,
	"SHOW":     true,
	"EXPLAIN":  true,
	"PRAGMA":   true,
}

// QuerySQL executes an arbitrary SQL query against DuckDB, enforcing read-only rules when readOnly is true.
func (s *Store) QuerySQL(ctx context.Context, query string, readOnly bool) (*SQLResult, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		if readOnly {
			return nil, fmt.Errorf("empty SQL query: %w", ErrReadOnlyViolation)
		}
		return nil, fmt.Errorf("SQL query is empty")
	}

	if readOnly {
		if err := validateReadOnlySQL(trimmed); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !readOnly {
		return scanSQLRows(func() (*sql.Rows, error) {
			return s.db.SQL().QueryContext(ctx, trimmed)
		})
	}

	conn, err := s.db.SQL().Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire SQL connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN TRANSACTION READ ONLY"); err != nil {
		return nil, wrapEngineError("begin read-only transaction", err)
	}
	// Deferred after scanSQLRows returns, so rows are already closed.
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	}()

	return scanSQLRows(func() (*sql.Rows, error) {
		return conn.QueryContext(ctx, trimmed)
	})
}

// wrapEngineError tags engine rejections of writes and config changes as read-only violations.
func wrapEngineError(msg string, err error) error {
	text := err.Error()
	if strings.Contains(text, "read-only mode") || strings.Contains(text, "configuration has been locked") {
		return fmt.Errorf("%s: %w: %w", msg, ErrReadOnlyViolation, err)
	}
	return fmt.Errorf("%s: %w", msg, err)
}

// scanSQLRows runs query and fully reads and closes its rows.
func scanSQLRows(query func() (*sql.Rows, error)) (*SQLResult, error) {
	rows, err := query()
	if err != nil {
		return nil, wrapEngineError("execute SQL", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("read SQL columns: %w", err)
	}
	if cols == nil {
		cols = []string{}
	}

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("read SQL column types: %w", err)
	}

	resultRows := make([][]any, 0)
	for rows.Next() {
		rawVals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range rawVals {
			ptrs[i] = &rawVals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("scan SQL row: %w", err)
		}
		normalized := make([]any, len(cols))
		for i, v := range rawVals {
			typeName := ""
			if i < len(colTypes) {
				typeName = colTypes[i].DatabaseTypeName()
			}
			normalized[i] = normalizeSQLValue(v, typeName)
		}
		resultRows = append(resultRows, normalized)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapEngineError("iterate SQL rows", err)
	}

	return &SQLResult{
		Columns:  cols,
		Rows:     resultRows,
		RowCount: len(resultRows),
	}, nil
}

// normalizeSQLValue converts DuckDB values into JSON-safe values. typeName is empty
// for values nested inside lists, structs and maps.
func normalizeSQLValue(v any, typeName string) any {
	switch val := v.(type) {
	case nil:
		return nil
	case []byte:
		if typeName == "UUID" && len(val) == 16 {
			var u duckdb.UUID
			copy(u[:], val)
			return u.String()
		}
		if utf8.Valid(val) {
			return string(val)
		}
		return `\x` + hex.EncodeToString(val)
	case time.Time:
		return val.UTC()
	case duckdb.Decimal:
		return json.Number(val.String())
	case float64:
		return normalizeFloat(val, val)
	case float32:
		return normalizeFloat(float64(val), val)
	case duckdb.OrderedMap:
		keys, values := val.Keys(), val.Values()
		out := make(map[string]any, len(keys))
		for i, k := range keys {
			out[fmt.Sprint(k)] = normalizeSQLValue(values[i], "")
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, e := range val {
			out[i] = normalizeSQLValue(e, "")
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, e := range val {
			out[k] = normalizeSQLValue(e, "")
		}
		return out
	default:
		return val
	}
}

func normalizeFloat(f float64, orig any) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	default:
		return orig
	}
}

func validateReadOnlySQL(query string) error {
	tokens, err := tokenizeSQL(query)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("empty SQL statement: %w", ErrReadOnlyViolation)
	}
	first := tokens[0]
	if first.kind != tokWord || !allowedReadOnlyStart[first.upper] {
		return fmt.Errorf("statement must start with SELECT, WITH, DESCRIBE, SHOW, EXPLAIN, or PRAGMA: %w", ErrReadOnlyViolation)
	}

	for i, tok := range tokens {
		if tok.kind == tokSemicolon && i != len(tokens)-1 {
			return fmt.Errorf("multiple SQL statements are not allowed in read-only mode: %w", ErrReadOnlyViolation)
		}
		if first.upper == "PRAGMA" && tok.kind == tokEquals {
			return fmt.Errorf("PRAGMA assignment is forbidden in read-only mode: %w", ErrReadOnlyViolation)
		}
	}
	return nil
}

func tokenizeSQL(q string) ([]sqlToken, error) {
	var tokens []sqlToken
	n := len(q)
	i := 0

	for i < n {
		// Skip whitespace (including multi-byte Unicode whitespace).
		r, width := utf8.DecodeRuneInString(q[i:])
		if unicode.IsSpace(r) {
			i += width
			continue
		}

		// Line comment: -- ...
		if i+1 < n && q[i] == '-' && q[i+1] == '-' {
			i += 2
			for i < n && q[i] != '\n' {
				i++
			}
			continue
		}

		// Block comment: /* ... */ (supports nesting).
		if i+1 < n && q[i] == '/' && q[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if i+1 < n && q[i] == '/' && q[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if i+1 < n && q[i] == '*' && q[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth > 0 {
				return nil, fmt.Errorf("unterminated SQL comment: %w", ErrReadOnlyViolation)
			}
			continue
		}

		// Escape single-quoted string literal: E'...' / e'...'
		if i+1 < n && (q[i] == 'E' || q[i] == 'e') && q[i+1] == '\'' && (i == 0 || !isEscapePrefixPrev(q[i-1])) {
			i += 2
			closed := false
			for i < n {
				if q[i] == '\\' {
					if i+1 < n {
						_, w := utf8.DecodeRuneInString(q[i+1:])
						i += 1 + w
						continue
					}
					i++
					break
				}
				if q[i] == '\'' {
					if i+1 < n && q[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated SQL string literal: %w", ErrReadOnlyViolation)
			}
			tokens = append(tokens, sqlToken{kind: tokOther})
			continue
		}

		// Single-quoted string literal: '...'
		if q[i] == '\'' {
			i++
			closed := false
			for i < n {
				if q[i] == '\'' {
					if i+1 < n && q[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated SQL string literal: %w", ErrReadOnlyViolation)
			}
			tokens = append(tokens, sqlToken{kind: tokOther})
			continue
		}

		// Double-quoted identifier: "..."
		if q[i] == '"' {
			i++
			closed := false
			for i < n {
				if q[i] == '"' {
					if i+1 < n && q[i+1] == '"' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated SQL quoted identifier: %w", ErrReadOnlyViolation)
			}
			tokens = append(tokens, sqlToken{kind: tokOther})
			continue
		}

		// Dollar-quoted string literal: $tag$...$tag$
		if q[i] == '$' {
			if tag, endIdx, ok := parseDollarTag(q, i); ok {
				closeIdx := strings.Index(q[endIdx:], tag)
				if closeIdx < 0 {
					return nil, fmt.Errorf("unterminated dollar-quoted SQL literal: %w", ErrReadOnlyViolation)
				}
				i = endIdx + closeIdx + len(tag)
				tokens = append(tokens, sqlToken{kind: tokOther})
				continue
			}
		}

		if q[i] == ';' {
			tokens = append(tokens, sqlToken{kind: tokSemicolon})
			i++
			continue
		}

		if q[i] == '=' {
			tokens = append(tokens, sqlToken{kind: tokEquals})
			i++
			continue
		}

		// Identifier / keyword.
		if isIdentStart(q[i]) {
			start := i
			i++
			for i < n && isIdentCont(q[i]) {
				i++
			}
			tokens = append(tokens, sqlToken{
				kind:  tokWord,
				upper: strings.ToUpper(q[start:i]),
			})
			continue
		}

		tokens = append(tokens, sqlToken{kind: tokOther})
		i++
	}

	return tokens, nil
}

func parseDollarTag(q string, start int) (tag string, afterTag int, ok bool) {
	j := start + 1
	for j < len(q) {
		c := q[j]
		if c == '$' {
			return q[start : j+1], j + 1, true
		}
		if !isIdentCont(c) {
			return "", 0, false
		}
		j++
	}
	return "", 0, false
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}

func isEscapePrefixPrev(b byte) bool {
	return isIdentCont(b) || b == '$'
}
