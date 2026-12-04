package oracle

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

// PrepareSQL prepares the text for Oracle: strips the trailing SQL*Plus slash
// and the trailing `;` of SQL statements. PL/SQL blocks keep the `;` (it is
// part of `END;`).
func PrepareSQL(sql string) string {
	text := strings.TrimRightFunc(sql, unicode.IsSpace)
	if stripped, ok := strings.CutSuffix(text, "/"); ok {
		// Only strips the slash when it is alone on the last line.
		if strings.HasSuffix(stripped, "\n") || strings.TrimRightFunc(stripped, unicode.IsSpace) == "" {
			text = strings.TrimRightFunc(stripped, unicode.IsSpace)
		}
	}
	if !IsPLSQL(text) {
		for {
			stripped, ok := strings.CutSuffix(text, ";")
			if !ok {
				break
			}
			text = strings.TrimRightFunc(stripped, unicode.IsSpace)
		}
	}
	return text
}

// IsPLSQL reports anonymous blocks and the creation of PL/SQL units.
func IsPLSQL(sql string) bool {
	kw := drivers.FirstKeywords(sql, 6)
	if len(kw) == 0 {
		return false
	}
	switch kw[0] {
	case "BEGIN", "DECLARE":
		return true
	case "CREATE":
	default:
		return false
	}
	i := 1
	if i < len(kw) && kw[i] == "OR" {
		i += 2 // OR REPLACE
	}
	if i < len(kw) && (kw[i] == "EDITIONABLE" || kw[i] == "NONEDITIONABLE" || kw[i] == "EDITIONING") {
		i++
	}
	if i >= len(kw) {
		return false
	}
	switch kw[i] {
	case "PROCEDURE", "FUNCTION", "PACKAGE", "TRIGGER", "TYPE", "LIBRARY", "JAVA":
		return true
	}
	return false
}

// statementKind classifies a statement by its first keyword, as the Oracle
// drivers do.
type statementKind int

const (
	kindOther statementKind = iota
	kindQuery
	kindDML
	kindPLSQL
	kindDDL
)

func classify(sql string) statementKind {
	text := strings.TrimLeftFunc(sql, func(r rune) bool { return unicode.IsSpace(r) || r == '(' })
	kw := drivers.FirstKeywords(text, 1)
	if len(kw) == 0 {
		return kindOther
	}
	switch kw[0] {
	case "DECLARE", "BEGIN", "CALL":
		return kindPLSQL
	case "SELECT", "WITH":
		return kindQuery
	case "INSERT", "UPDATE", "DELETE", "MERGE":
		return kindDML
	case "CREATE", "ALTER", "DROP", "GRANT", "REVOKE", "ANALYZE", "AUDIT", "COMMENT", "TRUNCATE":
		return kindDDL
	}
	return kindOther
}

// ---------------------------------------------------------------------------
// Editable results
//
// The protocol does not say which table a result column comes from, so the
// statement text is checked conservatively: one SELECT over exactly one
// table, with a select list of `*`, `alias.*` and plain columns. The table is
// resolved and its key read from the data dictionary in one query, cached
// per table name as written until DDL, ALTER SESSION or PL/SQL runs.
// ---------------------------------------------------------------------------

const (
	roTable   = "Read-only: only rows from a table can be edited."
	roJoin    = "Read-only: the result combines columns from several tables."
	roGrouped = "Read-only: grouped or distinct rows cannot be edited."
	roSet     = "Read-only: the result combines several queries."
	roComplex = "Read-only: the query is too complex to map its rows to a table."
	roUnknown = "Read-only: the table behind this result could not be identified."
	roRemote  = "Read-only: tables over database links cannot be edited."
)

type tokKind int

const (
	tokWord   tokKind = iota // unquoted word, uppercased
	tokQuoted                // quoted identifier, as written
	tokStr
	tokNum
	tokPunct
)

type token struct {
	kind tokKind
	text string
	ch   rune
}

func (t token) isPunct(c rune) bool  { return t.kind == tokPunct && t.ch == c }
func (t token) isWord(w string) bool { return t.kind == tokWord && t.text == w }

// lex returns the tokens of a statement, without comments. ok is false when a
// literal, quoted identifier or comment is not closed.
func lex(sql string) (out []token, ok bool) {
	c := []rune(sql)
	n := len(c)
	at := func(i int) rune {
		if i < n {
			return c[i]
		}
		return 0
	}
	isDigit := func(r rune) bool { return r >= '0' && r <= '9' }
	i := 0
	for i < n {
		ch, next := c[i], at(i+1)
		switch {
		case unicode.IsSpace(ch):
			i++
		case ch == '-' && next == '-':
			for i < n && c[i] != '\n' {
				i++
			}
		case ch == '/' && next == '*':
			i += 2
			for i+1 < n && !(c[i] == '*' && c[i+1] == '/') {
				i++
			}
			if i+1 >= n {
				return nil, false
			}
			i += 2
		case ch == '\'':
			end, ok := skipString(c, i)
			if !ok {
				return nil, false
			}
			i = end
			out = append(out, token{kind: tokStr})
		case (ch == 'q' || ch == 'Q') && next == '\'':
			end, ok := skipQString(c, i+1)
			if !ok {
				return nil, false
			}
			i = end
			out = append(out, token{kind: tokStr})
		case (ch == 'n' || ch == 'N') && next == '\'':
			end, ok := skipString(c, i+1)
			if !ok {
				return nil, false
			}
			i = end
			out = append(out, token{kind: tokStr})
		case (ch == 'n' || ch == 'N') && (next == 'q' || next == 'Q') && at(i+2) == '\'':
			end, ok := skipQString(c, i+2)
			if !ok {
				return nil, false
			}
			i = end
			out = append(out, token{kind: tokStr})
		case ch == '"':
			start := i + 1
			end := start
			for end < n && c[end] != '"' {
				end++
			}
			if end >= n || end == start {
				return nil, false
			}
			out = append(out, token{kind: tokQuoted, text: string(c[start:end])})
			i = end + 1
		case isDigit(ch) || (ch == '.' && isDigit(next)):
			for i < n && (isDigit(c[i]) || c[i] == '.') {
				i++
			}
			if i < n && (c[i] == 'e' || c[i] == 'E') {
				sign := 0
				if at(i+1) == '+' || at(i+1) == '-' {
					sign = 1
				}
				if isDigit(at(i + 1 + sign)) {
					i += 1 + sign
					for i < n && isDigit(c[i]) {
						i++
					}
				}
			}
			if i < n && (c[i] == 'f' || c[i] == 'F' || c[i] == 'd' || c[i] == 'D') {
				i++
			}
			out = append(out, token{kind: tokNum})
		case unicode.IsLetter(ch):
			start := i
			for i < n && (unicode.IsLetter(c[i]) || unicode.IsDigit(c[i]) || unicode.IsNumber(c[i]) ||
				c[i] == '_' || c[i] == '$' || c[i] == '#') {
				i++
			}
			out = append(out, token{kind: tokWord, text: strings.ToUpper(string(c[start:i]))})
		default:
			out = append(out, token{kind: tokPunct, ch: ch})
			i++
		}
	}
	return out, true
}

// skipString returns the end of a '...' literal that starts at quote.
func skipString(c []rune, quote int) (int, bool) {
	i := quote + 1
	for i < len(c) {
		if c[i] == '\'' {
			if i+1 < len(c) && c[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1, true
		}
		i++
	}
	return 0, false
}

// skipQString returns the end of a q'[...]' literal whose quote is at quote.
func skipQString(c []rune, quote int) (int, bool) {
	if quote+1 >= len(c) {
		return 0, false
	}
	closing := c[quote+1]
	switch closing {
	case '[':
		closing = ']'
	case '(':
		closing = ')'
	case '{':
		closing = '}'
	case '<':
		closing = '>'
	}
	for i := quote + 2; i+1 < len(c); i++ {
		if c[i] == closing && c[i+1] == '\'' {
			return i + 2, true
		}
	}
	return 0, false
}

type selItemKind int

const (
	selStar   selItemKind = iota // `*` (no qualifier) or `q.*`
	selColumn                    // a plain column
	selExpr                      // anything else
)

type selItem struct {
	kind  selItemKind
	qual  []string
	name  string
	alias *string
}

type selectShape struct {
	schema *string
	table  string
	alias  *string
	items  []selItem
}

func (s *selectShape) qualifierMatches(qual []string) bool {
	switch len(qual) {
	case 0:
		return true
	case 1:
		if s.alias != nil {
			return qual[0] == *s.alias
		}
		return qual[0] == s.table
	case 2:
		return s.alias == nil && s.schema != nil && qual[0] == *s.schema && qual[1] == s.table
	}
	return false
}

func nameTok(toks []token, i int) (string, bool) {
	if i < len(toks) && (toks[i].kind == tokWord || toks[i].kind == tokQuoted) {
		return toks[i].text, true
	}
	return "", false
}

func wordAt(toks []token, i int) string {
	if i < len(toks) && toks[i].kind == tokWord {
		return toks[i].text
	}
	return ""
}

// notAlias holds the words that end the table reference instead of naming
// its alias.
var notAlias = map[string]bool{
	"WHERE": true, "ORDER": true, "FETCH": true, "OFFSET": true, "FOR": true, "GROUP": true,
	"HAVING": true, "CONNECT": true, "START": true, "UNION": true, "INTERSECT": true,
	"MINUS": true, "EXCEPT": true, "JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true,
	"FULL": true, "CROSS": true, "NATURAL": true, "OUTER": true, "PIVOT": true, "UNPIVOT": true,
	"MODEL": true, "SAMPLE": true, "PARTITION": true, "SUBPARTITION": true, "AS": true,
	"VERSIONS": true, "MATCH_RECOGNIZE": true, "WINDOW": true, "LIMIT": true, "QUALIFY": true,
	"APPLY": true, "LATERAL": true, "WITH": true,
}

// parseSelect checks that the statement reads rows of one table and nothing
// else. On failure it returns the read-only reason.
func parseSelect(sql string) (*selectShape, string) {
	toks, ok := lex(sql)
	if !ok {
		return nil, roComplex
	}
	if wordAt(toks, 0) != "SELECT" {
		return nil, roTable
	}
	i := 1
	switch wordAt(toks, i) {
	case "DISTINCT", "UNIQUE":
		return nil, roGrouped
	case "ALL":
		i++
	}

	// Select list, up to FROM.
	var items []selItem
	depth := 0
	start := i
	for {
		if i >= len(toks) {
			return nil, roTable
		}
		t := toks[i]
		switch {
		case t.isPunct('('):
			depth++
		case t.isPunct(')'):
			if depth == 0 {
				return nil, roComplex
			}
			depth--
		case t.isPunct(',') && depth == 0:
			items = append(items, parseItem(toks[start:i]))
			start = i + 1
		case t.isWord("FROM") && depth == 0:
			items = append(items, parseItem(toks[start:i]))
		}
		if t.isWord("FROM") && depth == 0 {
			break
		}
		i++
	}

	// FROM [schema.]table [alias]
	i++
	if i < len(toks) && toks[i].isPunct('(') {
		return nil, roTable
	}
	first, ok := nameTok(toks, i)
	if !ok {
		return nil, roComplex
	}
	parts := []string{first}
	i++
	for i < len(toks) && toks[i].isPunct('.') {
		part, ok := nameTok(toks, i+1)
		if !ok {
			return nil, roComplex
		}
		parts = append(parts, part)
		i += 2
	}
	if len(parts) > 2 {
		return nil, roComplex
	}
	if i < len(toks) {
		// Table functions, `only (...)`, `lateral (...)`.
		if toks[i].isPunct('(') {
			return nil, roTable
		}
		if toks[i].isPunct('@') {
			return nil, roRemote
		}
	}
	var alias *string
	if i < len(toks) {
		t := toks[i]
		if t.kind == tokQuoted || (t.kind == tokWord && !notAlias[t.text]) {
			a := t.text
			alias = &a
			i++
		}
	}
	if i < len(toks) {
		t := toks[i]
		switch {
		case t.kind == tokWord:
			switch t.text {
			case "WHERE", "ORDER", "FETCH", "OFFSET", "FOR":
			case "JOIN", "INNER", "LEFT", "RIGHT", "FULL", "CROSS", "NATURAL", "OUTER", "APPLY":
				return nil, roJoin
			case "GROUP", "HAVING":
				return nil, roGrouped
			case "UNION", "INTERSECT", "MINUS", "EXCEPT":
				return nil, roSet
			default:
				return nil, roComplex
			}
		case t.isPunct(','):
			return nil, roJoin
		default:
			return nil, roComplex
		}
	}

	// The remaining clauses must not group, combine or walk the rows.
	rest := toks[i:]
	depth = 0
	for j, t := range rest {
		switch {
		case t.isPunct('('):
			depth++
		case t.isPunct(')'):
			if depth > 0 {
				depth--
			}
		case t.kind == tokWord && depth == 0:
			next := wordAt(rest, j+1)
			switch {
			case t.text == "GROUP" && next == "BY", t.text == "HAVING":
				return nil, roGrouped
			case t.text == "UNION", t.text == "INTERSECT", t.text == "MINUS", t.text == "EXCEPT":
				return nil, roSet
			case t.text == "CONNECT" && next == "BY", t.text == "START" && next == "WITH",
				t.text == "DIMENSION" && next == "BY", t.text == "ORDER" && next == "SIBLINGS":
				return nil, roComplex
			}
		}
	}

	shape := &selectShape{table: parts[len(parts)-1], alias: alias, items: items}
	if len(parts) == 2 {
		shape.schema = &parts[0]
	}
	return shape, ""
}

// parseItem reads one select-list item: `*`, `q.*`, a plain column with an
// optional alias, or anything else.
func parseItem(t []token) selItem {
	if len(t) == 1 && t[0].isPunct('*') {
		return selItem{kind: selStar}
	}
	var parts []string
	i := 0
	for {
		if i < len(t) && (t[i].kind == tokWord || t[i].kind == tokQuoted) {
			parts = append(parts, t[i].text)
		} else if i < len(t) && t[i].isPunct('*') && len(parts) > 0 && i+1 == len(t) {
			return selItem{kind: selStar, qual: parts}
		} else {
			return selItem{kind: selExpr}
		}
		i++
		if i < len(t) && t[i].isPunct('.') {
			i++
		} else {
			break
		}
	}
	if len(parts) > 3 {
		return selItem{kind: selExpr}
	}
	var alias *string
	rest := t[i:]
	switch {
	case len(rest) == 0:
	case len(rest) == 2 && rest[0].isWord("AS"):
		a, ok := nameTok(rest, 1)
		if !ok {
			return selItem{kind: selExpr}
		}
		alias = &a
	case len(rest) == 1:
		a, ok := nameTok(rest, 0)
		if !ok {
			return selItem{kind: selExpr}
		}
		alias = &a
	default:
		return selItem{kind: selExpr}
	}
	return selItem{kind: selColumn, qual: parts[:len(parts)-1], name: parts[len(parts)-1], alias: alias}
}

// tableInfo describes a table found in the data dictionary.
type tableInfo struct {
	owner string
	name  string
	// Visible columns in `select *` order.
	columns []tableColumn
	key     []string
	primary bool
}

type tableColumn struct {
	name      string
	typeName  string
	nullable  bool
	generated bool
}

// lookup is a cached dictionary lookup: a table, or the reason its rows are
// read-only.
type lookup struct {
	table    *tableInfo
	readOnly string
}

// resultColumns maps result columns (by their names in the result) to table
// columns: nil for expressions, and a nil slice when the result does not
// line up with the statement text.
func resultColumns(shape *selectShape, info *tableInfo, resultNames []string) []*tableColumn {
	var mapped []*tableColumn
	var expected []string
	for _, item := range shape.items {
		switch item.kind {
		case selStar:
			if !shape.qualifierMatches(item.qual) {
				return nil
			}
			for i := range info.columns {
				mapped = append(mapped, &info.columns[i])
				expected = append(expected, info.columns[i].name)
			}
		case selColumn:
			var found *tableColumn
			name := ""
			if shape.qualifierMatches(item.qual) {
				for i := range info.columns {
					if info.columns[i].name == item.name {
						found, name = &info.columns[i], info.columns[i].name
						if item.alias != nil {
							name = *item.alias
						}
						break
					}
				}
			}
			mapped = append(mapped, found)
			expected = append(expected, name)
		default:
			mapped = append(mapped, nil)
			expected = append(expected, "")
		}
	}
	if len(mapped) != len(resultNames) {
		return nil
	}
	for i, m := range mapped {
		if m != nil && resultNames[i] != expected[i] {
			return nil
		}
	}
	return mapped
}

// mapColumns maps result columns (by their names in the result) to table
// columns and finds the key in the result.
func mapColumns(shape *selectShape, info *tableInfo, resultNames []string) (*model.EditTarget, string) {
	mapped := resultColumns(shape, info, resultNames)
	if mapped == nil {
		return nil, "Read-only: the result columns could not be matched to table " + info.name + "."
	}
	columns := make([]*model.EditColumn, len(mapped))
	for i, m := range mapped {
		if m != nil && !m.generated && colTypeOf(m.typeName) != colNone {
			columns[i] = &model.EditColumn{Name: m.name, TypeName: m.typeName}
		}
	}

	key := make([]int, 0, len(info.key))
	for _, k := range info.key {
		found := -1
		for i, c := range columns {
			if c != nil && c.Name == k {
				found = i
				break
			}
		}
		if found >= 0 {
			key = append(key, found)
			continue
		}
		for _, m := range mapped {
			if m != nil && m.name == k {
				return nil, "Read-only: key column " + k + " has a type that cannot be edited here."
			}
		}
		kind := "key"
		if info.primary {
			kind = "primary key"
		}
		return nil, fmt.Sprintf("Read-only: add the %s columns (%s) to the query to edit rows.", kind, strings.Join(info.key, ", "))
	}
	owner := info.owner
	return &model.EditTarget{Schema: &owner, Table: info.name, Columns: columns, Key: key}, ""
}

// lookupSQL resolves a table name the way Oracle does (current schema, then
// public synonyms; one level of synonym) and reads its columns and keys, in
// one round trip.
const lookupSQL = `
with named as (
  select o.owner, o.object_name, o.object_type
    from all_objects o
   where o.owner = nvl(:1, sys_context('USERENV', 'CURRENT_SCHEMA'))
     and o.object_name = :2
     and o.subobject_name is null
     and o.object_type in ('TABLE', 'VIEW', 'SYNONYM', 'MATERIALIZED VIEW')
  union all
  select s.owner, s.synonym_name, 'SYNONYM'
    from all_synonyms s
   where :3 is null and s.owner = 'PUBLIC' and s.synonym_name = :4
     and not exists (
       select 1 from all_objects o
        where o.owner = sys_context('USERENV', 'CURRENT_SCHEMA')
          and o.object_name = :5
          and o.subobject_name is null
          and o.object_type in ('TABLE', 'VIEW', 'SYNONYM', 'MATERIALIZED VIEW'))
),
resolved as (
  select n.object_type kind, n.owner, n.object_name name
    from named n
   where n.object_type <> 'SYNONYM'
  union all
  select case when s.db_link is not null then 'REMOTE'
              else nvl(o.object_type, 'MISSING') end,
         s.table_owner, s.table_name
    from named n
    join all_synonyms s on s.owner = n.owner and s.synonym_name = n.object_name
    left join all_objects o on o.owner = s.table_owner and o.object_name = s.table_name
         and o.subobject_name is null
         and o.object_type in ('TABLE', 'VIEW', 'SYNONYM', 'MATERIALIZED VIEW')
   where n.object_type = 'SYNONYM'
)
select 'O', r.kind, r.owner, r.name, cast(null as varchar2(3)), cast(null as varchar2(40))
  from resolved r
union all
select 'C', c.column_name,
       case
         when c.data_type in ('VARCHAR2', 'NVARCHAR2', 'CHAR', 'NCHAR', 'RAW')
           then c.data_type || '(' ||
                case when c.char_length > 0 then c.char_length else c.data_length end || ')'
         when c.data_type = 'NUMBER' and c.data_precision is not null
           then 'NUMBER(' || c.data_precision ||
                case when c.data_scale <> 0 then ',' || c.data_scale end || ')'
         when c.data_type = 'FLOAT' and c.data_precision is not null
           then 'FLOAT(' || c.data_precision || ')'
         else c.data_type end,
       c.nullable, c.virtual_column, to_char(c.column_id)
  from resolved r
  join all_tab_cols c on c.owner = r.owner and c.table_name = r.name
 where r.kind = 'TABLE' and c.hidden_column = 'NO' and c.column_id is not null
union all
select 'K', k.constraint_type, k.constraint_name, kc.column_name,
       cast(null as varchar2(3)), to_char(kc.position)
  from resolved r
  join all_constraints k on k.owner = r.owner and k.table_name = r.name
  join all_cons_columns kc on kc.owner = k.owner
       and kc.constraint_name = k.constraint_name and kc.table_name = k.table_name
 where r.kind = 'TABLE' and k.constraint_type in ('P', 'U') and k.status = 'ENABLED'`

func atoiOrMax(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return int(^uint(0) >> 1)
	}
	return n
}

// buildTableInfo builds the table description from the rows of lookupSQL.
func buildTableInfo(written string, rows [][]string) lookup {
	var kinds []string
	var owner, name string
	found := false
	type positioned struct {
		pos int
		col tableColumn
	}
	var cols []positioned
	type constraintKey struct{ kind, name string }
	type keyCol struct {
		pos  int
		name string
	}
	constraints := map[constraintKey][]keyCol{}
	for _, r := range rows {
		if len(r) < 6 {
			continue
		}
		switch r[0] {
		case "O":
			if r[1] == "TABLE" {
				owner, name, found = r[2], r[3], true
			}
			kinds = append(kinds, r[1])
		case "C":
			cols = append(cols, positioned{pos: atoiOrMax(r[5]), col: tableColumn{
				name: r[1], typeName: r[2], nullable: r[3] != "N", generated: r[4] == "YES",
			}})
		case "K":
			k := constraintKey{r[1], r[2]}
			constraints[k] = append(constraints[k], keyCol{pos: atoiOrMax(r[5]), name: r[3]})
		}
	}
	has := func(k string) bool {
		for _, x := range kinds {
			if x == k {
				return true
			}
		}
		return false
	}
	switch {
	case has("MATERIALIZED VIEW"):
		return lookup{readOnly: "Read-only: " + written + " is a materialized view."}
	case has("REMOTE"):
		return lookup{readOnly: roRemote}
	case has("VIEW"):
		return lookup{readOnly: "Read-only: " + written + " is a view; only tables can be edited."}
	case !found:
		return lookup{readOnly: roTable}
	}
	sort.SliceStable(cols, func(i, j int) bool { return cols[i].pos < cols[j].pos })
	columns := make([]tableColumn, len(cols))
	for i, c := range cols {
		columns[i] = c.col
	}

	// The primary key, else the narrowest unique key on NOT NULL columns.
	type candidate struct {
		primary bool
		name    string
		cols    []string
	}
	var keys []candidate
	for k, kc := range constraints {
		sort.SliceStable(kc, func(i, j int) bool { return kc[i].pos < kc[j].pos })
		names := make([]string, len(kc))
		for i, c := range kc {
			names[i] = c.name
		}
		primary := k.kind == "P"
		if !primary {
			allNotNull := true
			for _, n := range names {
				ok := false
				for _, c := range columns {
					if c.name == n && !c.nullable {
						ok = true
						break
					}
				}
				if !ok {
					allNotNull = false
					break
				}
			}
			if !allNotNull {
				continue
			}
		}
		keys = append(keys, candidate{primary: primary, name: k.name, cols: names})
	}
	// Ordered by constraint name first, as the dictionary rows were grouped.
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.primary != b.primary {
			return a.primary
		}
		if len(a.cols) != len(b.cols) {
			return len(a.cols) < len(b.cols)
		}
		return a.name < b.name
	})
	if len(keys) == 0 {
		return lookup{readOnly: "Read-only: table " + name + " has no primary key."}
	}
	return lookup{table: &tableInfo{owner: owner, name: name, columns: columns, key: keys[0].cols, primary: keys[0].primary}}
}
