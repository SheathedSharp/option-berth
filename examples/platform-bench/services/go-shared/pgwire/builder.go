package pgwire

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Ident quotes a PostgreSQL identifier, doubling embedded quotes.
func Ident(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// Literal renders a Go value as a SQL literal. Supported types are string,
// bool, ints/floats and nil. Unsupported values are rendered through Quote of
// their fmt string to avoid injection via Stringer surprises.
func Literal(value any) string {
	switch typed := value.(type) {
	case nil:
		return "NULL"
	case string:
		return Quote(typed)
	case *string:
		if typed == nil {
			return "NULL"
		}
		return Quote(*typed)
	case bool:
		if typed {
			return "TRUE"
		}
		return "FALSE"
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case int32:
		return strconv.FormatInt(int64(typed), 10)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		return Quote(fmt.Sprint(value))
	}
}

// Conditions accumulates AND-ed WHERE predicates with positional ordering
// preserved for deterministic SQL output.
type Conditions struct {
	clauses []string
	args    []any
}

// Where appends a condition using ? placeholders expanded to literals.
func (c *Conditions) Where(expr string, args ...any) *Conditions {
	expanded := expr
	for _, arg := range args {
		expanded = strings.Replace(expanded, "?", Literal(arg), 1)
	}
	c.clauses = append(c.clauses, expanded)
	return c
}

// Eq adds an equality condition; nil values become IS NULL.
func (c *Conditions) Eq(column string, value any) *Conditions {
	if value == nil {
		return c.Where(column + " IS NULL")
	}
	return c.Where(column+" = ?", value)
}

// In adds an IN condition; an empty slice renders FALSE.
func (c *Conditions) In(column string, values ...any) *Conditions {
	if len(values) == 0 {
		return c.Where("FALSE")
	}
	rendered := make([]string, 0, len(values))
	for _, value := range values {
		rendered = append(rendered, Literal(value))
	}
	return c.Where(column + " IN (" + strings.Join(rendered, ", ") + ")")
}

// Empty reports whether no predicates were added.
func (c *Conditions) Empty() bool { return len(c.clauses) == 0 }

// SQL renders the predicates joined with AND.
func (c *Conditions) SQL() string {
	return strings.Join(c.clauses, " AND ")
}

// SelectBuilder builds a SELECT statement with stable clause ordering.
type SelectBuilder struct {
	columns []string
	table   string
	alias   string
	where   Conditions
	order   []string
	limit   int
	offset  int
}

// Select starts a SELECT query.
func Select(columns ...string) *SelectBuilder {
	if len(columns) == 0 {
		columns = []string{"*"}
	}
	return &SelectBuilder{columns: append([]string(nil), columns...)}
}

// From sets the table and optional alias.
func (s *SelectBuilder) From(table string, alias ...string) *SelectBuilder {
	s.table = table
	if len(alias) > 0 {
		s.alias = alias[0]
	}
	return s
}

// Where adds an AND predicate.
func (s *SelectBuilder) Where(expr string, args ...any) *SelectBuilder {
	s.where.Where(expr, args...)
	return s
}

// OrderBy appends an ORDER BY expression (already validated/trusted).
func (s *SelectBuilder) OrderBy(expr string) *SelectBuilder {
	s.order = append(s.order, expr)
	return s
}

// Limit sets the row limit.
func (s *SelectBuilder) Limit(n int) *SelectBuilder {
	s.limit = n
	return s
}

// Offset sets the row offset.
func (s *SelectBuilder) Offset(n int) *SelectBuilder {
	s.offset = n
	return s
}

// String renders the query.
func (s *SelectBuilder) String() string {
	parts := []string{"SELECT " + strings.Join(s.columns, ", "), "FROM " + s.table}
	if s.alias != "" {
		parts[1] += " AS " + s.alias
	}
	if !s.where.Empty() {
		parts = append(parts, "WHERE "+s.where.SQL())
	}
	if len(s.order) > 0 {
		parts = append(parts, "ORDER BY "+strings.Join(s.order, ", "))
	}
	if s.limit > 0 {
		parts = append(parts, "LIMIT "+strconv.Itoa(s.limit))
	}
	if s.offset > 0 {
		parts = append(parts, "OFFSET "+strconv.Itoa(s.offset))
	}
	return strings.Join(parts, " ")
}

// InsertBuilder builds an INSERT statement. Values can be rendered through
// Build() with rows of values.
type InsertBuilder struct {
	table     string
	columns   []string
	rows      [][]any
	returning []string
	conflict  string
	update    []string
}

// Insert starts an INSERT into table with columns.
func Insert(table string, columns ...string) *InsertBuilder {
	return &InsertBuilder{table: table, columns: append([]string(nil), columns...)}
}

// Values appends one row; the row must match the column count.
func (i *InsertBuilder) Values(values ...any) *InsertBuilder {
	i.rows = append(i.rows, append([]any(nil), values...))
	return i
}

// OnConflictDoNothing adds ON CONFLICT (...) DO NOTHING (or ON CONFLICT DO
// NOTHING when target is empty).
func (i *InsertBuilder) OnConflictDoNothing(target string) *InsertBuilder {
	if target == "" {
		i.conflict = "ON CONFLICT DO NOTHING"
	} else {
		i.conflict = "ON CONFLICT (" + target + ") DO NOTHING"
	}
	return i
}

// OnConflictUpdate sets ON CONFLICT (target) DO UPDATE SET assignments.
func (i *InsertBuilder) OnConflictUpdate(target string, assignments ...string) *InsertBuilder {
	i.conflict = "ON CONFLICT (" + target + ") DO UPDATE SET " + strings.Join(assignments, ", ")
	return i
}

// Returning appends a RETURNING clause.
func (i *InsertBuilder) Returning(columns ...string) *InsertBuilder {
	i.returning = append([]string(nil), columns...)
	return i
}

// Build renders the INSERT and an error when rows are malformed.
func (i *InsertBuilder) Build() (string, error) {
	if i.table == "" {
		return "", fmt.Errorf("insert table is required")
	}
	if len(i.columns) == 0 {
		return "", fmt.Errorf("insert columns are required")
	}
	if len(i.rows) == 0 {
		return "", fmt.Errorf("insert requires at least one row")
	}
	rendered := make([]string, 0, len(i.rows))
	for index, row := range i.rows {
		if len(row) != len(i.columns) {
			return "", fmt.Errorf("row %d has %d values, want %d", index, len(row), len(i.columns))
		}
		values := make([]string, len(row))
		for col, value := range row {
			values[col] = Literal(value)
		}
		rendered = append(rendered, "("+strings.Join(values, ", ")+")")
	}
	var sb strings.Builder
	sb.WriteString("INSERT INTO ")
	sb.WriteString(i.table)
	sb.WriteString(" (")
	sb.WriteString(strings.Join(i.columns, ", "))
	sb.WriteString(") VALUES ")
	sb.WriteString(strings.Join(rendered, ", "))
	if i.conflict != "" {
		sb.WriteString(" ")
		sb.WriteString(i.conflict)
	}
	if len(i.returning) > 0 {
		sb.WriteString(" RETURNING ")
		sb.WriteString(strings.Join(i.returning, ", "))
	}
	return sb.String(), nil
}

// UpdateBuilder builds an UPDATE with SET assignments and WHERE conditions.
type UpdateBuilder struct {
	table     string
	sets      []string
	where     Conditions
	returning []string
}

// Update starts an UPDATE for table.
func Update(table string) *UpdateBuilder {
	return &UpdateBuilder{table: table}
}

// Set adds a column = value assignment.
func (u *UpdateBuilder) Set(column string, value any) *UpdateBuilder {
	u.sets = append(u.sets, column+" = "+Literal(value))
	return u
}

// Where adds an AND predicate.
func (u *UpdateBuilder) Where(expr string, args ...any) *UpdateBuilder {
	u.where.Where(expr, args...)
	return u
}

// Returning appends a RETURNING clause.
func (u *UpdateBuilder) Returning(columns ...string) *UpdateBuilder {
	u.returning = append([]string(nil), columns...)
	return u
}

// String renders the UPDATE.
func (u *UpdateBuilder) String() string {
	parts := []string{"UPDATE " + u.table, "SET " + strings.Join(u.sets, ", ")}
	if !u.where.Empty() {
		parts = append(parts, "WHERE "+u.where.SQL())
	}
	if len(u.returning) > 0 {
		parts = append(parts, "RETURNING "+strings.Join(u.returning, ", "))
	}
	return strings.Join(parts, " ")
}

// RowMap converts a slice of PgWire rows into plain string maps, dropping
// pointers for JSON-friendly responses.
func RowMap(rows []Row) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := make(map[string]any, len(row))
		keys := make([]string, 0, len(row))
		for key := range row {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if row[key] == nil {
				item[key] = nil
				continue
			}
			item[key] = *row[key]
		}
		out = append(out, item)
	}
	return out
}
