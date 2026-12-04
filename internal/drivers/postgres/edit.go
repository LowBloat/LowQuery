package postgres

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	notATable    = "Read-only: only rows from a table can be edited."
	joinsTables  = "Read-only: the query joins tables; select from one table to edit its rows."
	severalTabs  = "Read-only: the result combines columns from several tables."
	severalQs    = "Read-only: the result combines rows from several queries."
	keyUnreadMsg = "Read-only: the table's key could not be read."
)

// origin is the table OID and attribute number the server reports for a
// result column; zero means none (an expression).
type origin struct {
	table  uint32
	column int16
}

// metaColumn is one table column: attribute number, name and type as in
// DDL.
type metaColumn struct {
	attnum int16
	name   string
	typ    string
}

// tableMeta is the catalog data of a table behind a result.
type tableMeta struct {
	schema string
	name   string
	// pg_class.relkind: r table, p partitioned table, v view...
	kind    string
	columns []metaColumn
	// Attribute numbers of the primary key, or of a unique key whose
	// columns are all NOT NULL, in key order; nil when there is none.
	key     []int16
	primary bool
}

// tableMetaSQL returns one row per column, all values as text (simple
// protocol). The chosen key is the primary key, else the narrowest valid
// unique index without expressions or predicate whose key columns are all
// NOT NULL.
func tableMetaSQL(oid uint32) string {
	return fmt.Sprintf(`SELECT n.nspname, c.relname, c.relkind, a.attnum, a.attname,
                pg_catalog.format_type(a.atttypid, a.atttypmod), k.cols, k.indisprimary
         FROM pg_catalog.pg_class c
         JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
         LEFT JOIN pg_catalog.pg_attribute a
                ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
         LEFT JOIN LATERAL (
             SELECT (SELECT string_agg(u.k::text, ',' ORDER BY u.o)
                     FROM unnest(i.indkey::int2[]) WITH ORDINALITY u(k, o)
                     WHERE u.o <= i.indnkeyatts) AS cols,
                    i.indisprimary
             FROM pg_catalog.pg_index i
             WHERE i.indrelid = c.oid AND i.indisunique AND i.indisvalid
               AND (i.indisprimary OR (
                    i.indpred IS NULL AND i.indexprs IS NULL
                    AND NOT EXISTS (
                        SELECT 1
                        FROM unnest(i.indkey::int2[]) WITH ORDINALITY u(k, o)
                        JOIN pg_catalog.pg_attribute x
                          ON x.attrelid = c.oid AND x.attnum = u.k
                        WHERE u.o <= i.indnkeyatts AND NOT x.attnotnull)))
             ORDER BY i.indisprimary DESC, i.indnkeyatts, i.indexrelid
             LIMIT 1) k ON true
         WHERE c.oid = %d
         ORDER BY a.attnum`, oid)
}

func cell(row []*string, i int) *string {
	if i < len(row) {
		return row[i]
	}
	return nil
}

// parseTableMeta reads the rows of tableMetaSQL; nil when they do not
// describe a table.
func parseTableMeta(rows [][]*string) *tableMeta {
	if len(rows) == 0 {
		return nil
	}
	first := rows[0]
	schema, name, kind := cell(first, 0), cell(first, 1), cell(first, 2)
	if schema == nil || name == nil || kind == nil {
		return nil
	}
	m := &tableMeta{schema: *schema, name: *name, kind: *kind}
	if cols := cell(first, 6); cols != nil {
		for _, k := range strings.Split(*cols, ",") {
			if n, err := strconv.ParseInt(strings.TrimSpace(k), 10, 16); err == nil {
				m.key = append(m.key, int16(n))
			}
		}
	}
	for _, row := range rows {
		attnum, col, typ := cell(row, 3), cell(row, 4), cell(row, 5)
		if attnum == nil || col == nil || typ == nil {
			continue
		}
		n, err := strconv.ParseInt(*attnum, 10, 16)
		if err != nil {
			return nil
		}
		m.columns = append(m.columns, metaColumn{int16(n), *col, *typ})
	}
	if p := cell(first, 7); p != nil && *p == "t" {
		m.primary = true
	}
	return m
}

// singleTable is the one table all base columns come from.
func singleTable(origins []origin) (uint32, string) {
	var table uint32
	for _, o := range origins {
		switch {
		case o.table == 0:
		case table == 0:
			table = o.table
		case table != o.table:
			return 0, severalTabs
		}
	}
	if table == 0 {
		return 0, notATable
	}
	return table, ""
}

func (m *tableMeta) column(attnum int16) *metaColumn {
	for i := range m.columns {
		if m.columns[i].attnum == attnum {
			return &m.columns[i]
		}
	}
	return nil
}

// targetFor builds the edit target of a result from one table, or says
// why it is read-only.
func targetFor(meta *tableMeta, oid uint32, origins []origin) (*model.EditTarget, string) {
	if meta.kind != "r" && meta.kind != "p" {
		return nil, notATable
	}
	if meta.key == nil {
		return nil, fmt.Sprintf("Read-only: table %s has no primary key.", meta.name)
	}
	columns := make([]*model.EditColumn, len(origins))
	for i, o := range origins {
		if o.table == oid && o.column != 0 {
			if c := meta.column(o.column); c != nil {
				columns[i] = &model.EditColumn{Name: c.name, TypeName: c.typ}
			}
		}
	}
	key := make([]int, 0, len(meta.key))
	missing := false
	for _, k := range meta.key {
		pos := -1
		for i, o := range origins {
			if o.table == oid && o.column == k {
				pos = i
				break
			}
		}
		if pos < 0 || columns[pos] == nil {
			missing = true
			continue
		}
		key = append(key, pos)
	}
	if missing {
		names := make([]string, len(meta.key))
		for i, k := range meta.key {
			names[i] = "?"
			if c := meta.column(k); c != nil {
				names[i] = c.name
			}
		}
		what := "key"
		if meta.primary {
			what = "primary key"
		}
		return nil, fmt.Sprintf("Read-only: add the %s columns (%s) to the query to edit rows.",
			what, strings.Join(names, ", "))
	}
	schema := meta.schema
	return &model.EditTarget{Schema: &schema, Table: meta.name, Columns: columns, Key: key}, ""
}

type tokenKind uint8

const (
	tokWord tokenKind = iota
	tokOpen
	tokClose
	tokComma
)

// sqlToken is a keyword (uppercased) or the punctuation that shapes
// clauses, outside strings, quoted identifiers, comments and dollar quotes.
type sqlToken struct {
	kind tokenKind
	word string
}

func isWordByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 0x80
}

func sqlTokens(sql string) []sqlToken {
	var tokens []sqlToken
	b := sql
	at := func(i int) byte {
		if i < len(b) {
			return b[i]
		}
		return 0
	}
	i := 0
	for i < len(b) {
		c := b[i]
		prevWord := i > 0 && isWordByte(b[i-1])
		switch {
		case c == '-' && at(i+1) == '-':
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case c == '/' && at(i+1) == '*':
			// Block comments nest.
			depth := 0
			for i < len(b) {
				if b[i] == '/' && at(i+1) == '*' {
					depth++
					i += 2
				} else if b[i] == '*' && at(i+1) == '/' {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
		case c == '\'' || c == '"':
			// E'...' strings accept backslash escapes.
			escapes := c == '\'' && i > 0 && (b[i-1] == 'e' || b[i-1] == 'E') &&
				!(i > 1 && isWordByte(b[i-2]))
			i++
			for i < len(b) {
				if escapes && b[i] == '\\' {
					i += 2
				} else if b[i] == c {
					if at(i+1) == c {
						i += 2
					} else {
						break
					}
				} else {
					i++
				}
			}
			i++
		case c == '$' && !prevWord:
			// Dollar quote: $$...$$ or $tag$...$tag$.
			j := i + 1
			for j < len(b) && (b[j] >= 'a' && b[j] <= 'z' || b[j] >= 'A' && b[j] <= 'Z' ||
				b[j] >= '0' && b[j] <= '9' || b[j] == '_' || b[j] >= 0x80) {
				j++
			}
			next := at(i + 1)
			if j < len(b) && b[j] == '$' && !(i+1 < len(b) && next >= '0' && next <= '9') {
				tag := b[i : j+1]
				if end := strings.Index(b[j+1:], tag); end >= 0 {
					i = j + 1 + end + len(tag)
				} else {
					i = len(b)
				}
			} else {
				i++
			}
		case isWordByte(c) && !prevWord:
			start := i
			for i < len(b) && isWordByte(b[i]) {
				i++
			}
			tokens = append(tokens, sqlToken{kind: tokWord, word: asciiOnlyUpper(b[start:i])})
		default:
			switch c {
			case '(':
				tokens = append(tokens, sqlToken{kind: tokOpen})
			case ')':
				tokens = append(tokens, sqlToken{kind: tokClose})
			case ',':
				tokens = append(tokens, sqlToken{kind: tokComma})
			}
			i++
		}
	}
	return tokens
}

// asciiOnlyUpper uppercases ASCII letters only and leaves other bytes as
// they are.
func asciiOnlyUpper(s string) string {
	out := []byte(s)
	for i, c := range out {
		if c >= 'a' && c <= 'z' {
			out[i] = c - ('a' - 'A')
		}
	}
	return string(out)
}

// hasUnion says whether UNION appears as a keyword.
func hasUnion(tokens []sqlToken) bool {
	for _, t := range tokens {
		if t.kind == tokWord && t.word == "UNION" {
			return true
		}
	}
	return false
}

// joinsTablesIn says whether the query joins tables at any depth: a JOIN
// keyword, or a comma in a FROM list. Both sides of a self-join report the
// same table OID, so the row description alone cannot tell them apart.
func joinsTablesIn(tokens []sqlToken) bool {
	// One entry per paren depth: inside a FROM list at that depth.
	inFrom := []bool{false}
	for _, t := range tokens {
		switch t.kind {
		case tokOpen:
			inFrom = append(inFrom, false)
		case tokClose:
			if len(inFrom) > 1 {
				inFrom = inFrom[:len(inFrom)-1]
			}
		case tokComma:
			if inFrom[len(inFrom)-1] {
				return true
			}
		case tokWord:
			switch t.word {
			case "JOIN":
				return true
			case "FROM":
				inFrom[len(inFrom)-1] = true
			case "WHERE", "GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR",
				"UNION", "INTERSECT", "EXCEPT":
				inFrom[len(inFrom)-1] = false
			}
		}
	}
	return false
}

type changeKind uint8

const (
	changeUpdate changeKind = iota
	changeDelete
	changeInsert
)

// builtChange is one statement ready to run, with its parameters in
// order (text format; nil is NULL).
type builtChange struct {
	kind   changeKind
	sql    string
	params []*string
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func qualifiedTable(t *model.EditTarget) string {
	if t.Schema != nil {
		return quoteIdent(*t.Schema) + "." + quoteIdent(t.Table)
	}
	return quoteIdent(t.Table)
}

func editColumn(t *model.EditTarget, index int) (*model.EditColumn, error) {
	if index >= 0 && index < len(t.Columns) && t.Columns[index] != nil {
		return t.Columns[index], nil
	}
	return nil, apperr.Invalidf("Column %d cannot be edited.", index+1)
}

// placeholder is $n, routed through numeric for money, whose own input
// depends on lc_monetary.
func placeholder(n int, c *model.EditColumn) string {
	if c.TypeName == "money" {
		return fmt.Sprintf("$%d::numeric::money", n)
	}
	return fmt.Sprintf("$%d", n)
}

func checkValue(v *string) (*string, error) {
	if v != nil && strings.Contains(*v, "… (") {
		return nil, apperr.New(apperr.Invalid, "This value is only a preview and cannot be saved.")
	}
	return v, nil
}

type assignment struct {
	column *model.EditColumn
	value  *string
}

// assignments returns the table columns and values of a change; a column
// given twice keeps the last value.
func assignments(t *model.EditTarget, values []model.CellValue) ([]assignment, error) {
	out := make([]assignment, 0, len(values))
	for _, v := range values {
		column, err := editColumn(t, v.Column)
		if err != nil {
			return nil, err
		}
		value, err := checkValue(v.Value)
		if err != nil {
			return nil, err
		}
		found := false
		for i := range out {
			if out[i].column.Name == column.Name {
				out[i].value = value
				found = true
				break
			}
		}
		if !found {
			out = append(out, assignment{column, value})
		}
	}
	return out, nil
}

func whereKey(t *model.EditTarget, key []*string, params *[]*string) (string, error) {
	if len(key) != len(t.Key) {
		return "", apperr.New(apperr.Invalid, "The row key does not match the result's key columns.")
	}
	parts := make([]string, 0, len(key))
	for i, index := range t.Key {
		column, err := editColumn(t, index)
		if err != nil {
			return "", err
		}
		value, err := checkValue(key[i])
		if err != nil {
			return "", err
		}
		if value == nil {
			parts = append(parts, quoteIdent(column.Name)+" IS NULL")
			continue
		}
		*params = append(*params, value)
		parts = append(parts, quoteIdent(column.Name)+" = "+placeholder(len(*params), column))
	}
	return strings.Join(parts, " AND "), nil
}

// buildChange returns the statement for one change; nil for an update
// without values.
func buildChange(t *model.EditTarget, change model.RowChange) (*builtChange, error) {
	table := qualifiedTable(t)
	var params []*string
	switch change.Op {
	case model.OpUpdate:
		sets, err := assignments(t, change.Values)
		if err != nil {
			return nil, err
		}
		if len(sets) == 0 {
			return nil, nil
		}
		setSQL := make([]string, 0, len(sets))
		for _, s := range sets {
			params = append(params, s.value)
			setSQL = append(setSQL, quoteIdent(s.column.Name)+" = "+placeholder(len(params), s.column))
		}
		filter, err := whereKey(t, change.Key, &params)
		if err != nil {
			return nil, err
		}
		return &builtChange{
			kind:   changeUpdate,
			sql:    "UPDATE " + table + " SET " + strings.Join(setSQL, ", ") + " WHERE " + filter,
			params: params,
		}, nil
	case model.OpDelete:
		filter, err := whereKey(t, change.Key, &params)
		if err != nil {
			return nil, err
		}
		return &builtChange{kind: changeDelete, sql: "DELETE FROM " + table + " WHERE " + filter, params: params}, nil
	case model.OpInsert:
		sets, err := assignments(t, change.Values)
		if err != nil {
			return nil, err
		}
		if len(sets) == 0 {
			return &builtChange{kind: changeInsert, sql: "INSERT INTO " + table + " DEFAULT VALUES"}, nil
		}
		names := make([]string, 0, len(sets))
		slots := make([]string, 0, len(sets))
		for _, s := range sets {
			params = append(params, s.value)
			names = append(names, quoteIdent(s.column.Name))
			slots = append(slots, placeholder(len(params), s.column))
		}
		return &builtChange{
			kind: changeInsert,
			sql: "INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") VALUES (" +
				strings.Join(slots, ", ") + ")",
			params: params,
		}, nil
	}
	return nil, apperr.Invalidf("Unknown change %q.", change.Op)
}
