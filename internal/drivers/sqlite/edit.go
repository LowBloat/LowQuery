package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

const unknownTable = "Read-only: the table behind this result could not be identified."

type tableKey struct{ db, table string }

// tableMeta holds the keys and columns of a table behind editable results.
type tableMeta struct {
	// Column names, with whether each one can be written (generated and
	// hidden columns cannot).
	columns []metaColumn
	// Primary key columns in key order.
	pk []string
	// UNIQUE keys whose columns are all NOT NULL.
	unique [][]string
}

type metaColumn struct {
	name     string
	writable bool
}

// origin is the database, table and column behind a result column.
type origin struct{ db, table, column string }

// columnOrigins returns the origin of each result column, nil for
// expressions.
func columnOrigins(stmt *sqlite3.Stmt) []*origin {
	n := stmt.ColumnCount()
	out := make([]*origin, n)
	for i := range n {
		o := origin{
			db:     stmt.ColumnDatabaseName(i),
			table:  stmt.ColumnTableName(i),
			column: stmt.ColumnOriginName(i),
		}
		if o.db != "" && o.table != "" && o.column != "" {
			out[i] = &o
		}
	}
	return out
}

// asciiEqualFold compares names ignoring ASCII case, as SQLite does.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// editTarget returns the table an editable result comes from, or why it is
// read-only.
func (s *Session) editTarget(sql string, origins []*origin, decls []string) (*model.EditTarget, string) {
	var first *origin
	for _, o := range origins {
		if o == nil {
			continue
		}
		if first == nil {
			first = o
		} else if o.db != first.db || o.table != first.table {
			return nil, "Read-only: the result combines columns from several tables."
		}
	}
	if first == nil {
		return nil, "Read-only: only rows from a table can be edited."
	}
	shape, err := s.queryPlan(sql)
	if err != nil {
		return nil, unknownTable
	}
	if shape.compound {
		return nil, "Read-only: the result combines rows from several queries."
	}
	if shape.sources != 1 {
		return nil, "Read-only: the result combines rows from several tables."
	}
	meta, err := s.tableMeta(first.db, first.table)
	if err != nil {
		return nil, unknownTable
	}
	return buildTarget(first.db, first.table, meta, origins, decls)
}

func buildTarget(db, table string, meta *tableMeta, origins []*origin, decls []string) (*model.EditTarget, string) {
	hasRowid := len(meta.pk) == 0 && !slices.ContainsFunc(meta.columns, func(c metaColumn) bool {
		return asciiEqualFold(c.name, "rowid")
	})
	columns := make([]*model.EditColumn, len(origins))
	for i, o := range origins {
		if o == nil {
			continue
		}
		at := slices.IndexFunc(meta.columns, func(c metaColumn) bool { return asciiEqualFold(c.name, o.column) })
		switch {
		case at >= 0:
			if c := meta.columns[at]; c.writable {
				decl := ""
				if i < len(decls) {
					decl = decls[i]
				}
				columns[i] = &model.EditColumn{Name: c.name, TypeName: decl}
			}
		// rowid, oid and _rowid_ all report "rowid".
		case hasRowid && asciiEqualFold(o.column, "rowid"):
			columns[i] = &model.EditColumn{Name: "rowid", TypeName: "INTEGER"}
		}
	}
	find := func(name string) int {
		return slices.IndexFunc(columns, func(c *model.EditColumn) bool {
			return c != nil && asciiEqualFold(c.Name, name)
		})
	}
	all := func(names []string) []int {
		key := make([]int, 0, len(names))
		for _, n := range names {
			i := find(n)
			if i < 0 {
				return nil
			}
			key = append(key, i)
		}
		return key
	}
	var key []int
	if len(meta.pk) > 0 {
		if key = all(meta.pk); key == nil {
			return nil, fmt.Sprintf("Read-only: add the primary key columns (%s) to the query to edit rows.",
				strings.Join(meta.pk, ", "))
		}
	} else {
		for _, u := range meta.unique {
			if key = all(u); key != nil {
				break
			}
		}
		if key == nil && hasRowid {
			if i := find("rowid"); i >= 0 {
				key = []int{i}
			}
		}
	}
	switch {
	case key != nil:
		return &model.EditTarget{Schema: model.Str(db), Table: table, Columns: columns, Key: key}, ""
	case hasRowid:
		return nil, fmt.Sprintf("Read-only: table %s has no primary key; add rowid to the query to edit rows.", table)
	}
	return nil, fmt.Sprintf("Read-only: table %s has no primary key.", table)
}

func (s *Session) tableMeta(db, table string) (*tableMeta, error) {
	key := tableKey{db, table}
	if meta, ok := s.catalog[key]; ok {
		return meta, nil
	}
	meta, err := s.loadTableMeta(db, table)
	if err != nil {
		return nil, err
	}
	s.catalog[key] = meta
	return meta, nil
}

// query runs sql with text parameters and calls row for each result row.
func (s *Session) query(sql string, params []string, row func(*sqlite3.Stmt)) error {
	stmt, _, err := s.conn.Prepare(sql)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, p := range params {
		if err := stmt.BindText(i+1, p); err != nil {
			return err
		}
	}
	for stmt.Step() {
		row(stmt)
	}
	return stmt.Err()
}

func (s *Session) loadTableMeta(db, table string) (*tableMeta, error) {
	meta := &tableMeta{}
	type pkColumn struct {
		position int64
		name     string
	}
	var pk []pkColumn
	var notNull []string
	err := s.query(`SELECT name, "notnull", pk, hidden FROM pragma_table_xinfo(?1, ?2) ORDER BY cid`,
		[]string{table, db}, func(st *sqlite3.Stmt) {
			name := st.ColumnText(0)
			if st.ColumnInt64(1) != 0 {
				notNull = append(notNull, strings.ToLower(name))
			}
			if position := st.ColumnInt64(2); position > 0 {
				pk = append(pk, pkColumn{position, name})
			}
			// hidden: 1 virtual table hidden column, 2 and 3 generated.
			meta.columns = append(meta.columns, metaColumn{name, st.ColumnInt64(3) == 0})
		})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(pk, func(a, b pkColumn) int {
		if a.position != b.position {
			return int(a.position - b.position)
		}
		return strings.Compare(a.name, b.name)
	})
	for _, c := range pk {
		meta.pk = append(meta.pk, c.name)
	}

	// Expression columns of an index have no name: such an index is not
	// usable as a key.
	type index struct {
		name    string
		columns []string
		usable  bool
	}
	var indexes []*index
	err = s.query(`SELECT il.name, ii.name FROM pragma_index_list(?1, ?2) AS il, `+
		`pragma_index_info(il.name, ?2) AS ii `+
		`WHERE il."unique" AND NOT il.partial AND il.origin <> 'pk' `+
		`ORDER BY il.seq, ii.seqno`,
		[]string{table, db}, func(st *sqlite3.Stmt) {
			name := st.ColumnText(0)
			if len(indexes) == 0 || indexes[len(indexes)-1].name != name {
				indexes = append(indexes, &index{name: name, usable: true})
			}
			entry := indexes[len(indexes)-1]
			if st.ColumnType(1) != sqlite3.NULL {
				column := st.ColumnText(1)
				if slices.Contains(notNull, strings.ToLower(column)) {
					entry.columns = append(entry.columns, column)
					return
				}
			}
			entry.usable = false
		})
	if err != nil {
		return nil, err
	}
	for _, ix := range indexes {
		if ix.usable && len(ix.columns) > 0 {
			meta.unique = append(meta.unique, ix.columns)
		}
	}
	return meta, nil
}

// planShape is what EXPLAIN QUERY PLAN says about where the rows come from.
type planShape struct {
	// UNION, INTERSECT, EXCEPT or a recursive CTE produces rows.
	compound bool
	// Table scans that produce rows (joins count each table).
	sources int
}

type planLine struct {
	id, parent int64
	detail     string
}

func (s *Session) queryPlan(sql string) (planShape, error) {
	stmt, err := s.prepare("EXPLAIN QUERY PLAN " + sql)
	if err != nil {
		return planShape{}, err
	}
	if stmt == nil {
		return planShape{}, apperr.Internalf("empty plan")
	}
	defer stmt.Close()
	// Parameters stay unbound (NULL), as in Execute.
	var lines []planLine
	for stmt.Step() {
		lines = append(lines, planLine{stmt.ColumnInt64(0), stmt.ColumnInt64(1), stmt.ColumnText(3)})
	}
	if err := stmt.Err(); err != nil {
		return planShape{}, err
	}
	return readPlan(lines), nil
}

// readPlan reads plan rows. Subqueries in expressions (WHERE, select list)
// do not add rows; scans of a co-routine or materialized subquery read rows
// already counted inside it; an OR over several indexes is one scan.
func readPlan(lines []planLine) planShape {
	ancestors := func(i int) []int {
		var out []int
		parent := lines[i].parent
		for parent != 0 && len(out) < len(lines) {
			p := slices.IndexFunc(lines, func(l planLine) bool { return l.id == parent })
			if p < 0 {
				break
			}
			out = append(out, p)
			parent = lines[p].parent
		}
		return out
	}
	hasPrefix := func(d string, prefixes ...string) bool {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(d, p) })
	}
	inExpression := func(d string) bool {
		return hasPrefix(d, "SCALAR SUBQUERY", "CORRELATED SCALAR SUBQUERY",
			"LIST SUBQUERY", "CORRELATED LIST SUBQUERY")
	}
	subqueryName := func(d string) (string, bool) {
		if name, ok := strings.CutPrefix(d, "CO-ROUTINE "); ok {
			return name, true
		}
		return strings.CutPrefix(d, "MATERIALIZE ")
	}
	names := func(rest, name string) bool {
		r, ok := strings.CutPrefix(rest, name)
		return ok && (r == "" || strings.HasPrefix(r, " "))
	}
	var shape planShape
	for i, line := range lines {
		detail := line.detail
		up := ancestors(i)
		if inExpression(detail) || slices.ContainsFunc(up, func(a int) bool { return inExpression(lines[a].detail) }) {
			continue
		}
		if hasPrefix(detail, "COMPOUND", "MERGE (", "SETUP", "RECURSIVE STEP", "LEFT-MOST SUBQUERY") {
			shape.compound = true
		}
		if strings.HasPrefix(detail, "MULTI-INDEX OR") {
			shape.sources++
			continue
		}
		if slices.ContainsFunc(up, func(a int) bool { return strings.HasPrefix(lines[a].detail, "MULTI-INDEX OR") }) {
			continue
		}
		rest, ok := strings.CutPrefix(detail, "SCAN ")
		if !ok {
			if rest, ok = strings.CutPrefix(detail, "SEARCH "); !ok {
				continue
			}
		}
		// A constant row, or an EXISTS turned into a semi-join: no rows.
		if strings.HasPrefix(rest, "CONSTANT ROW") || strings.Contains(rest, " EXISTS") {
			continue
		}
		readsSubquery := false
		for j, l := range lines {
			if name, ok := subqueryName(l.detail); ok && names(rest, name) && !slices.Contains(up, j) {
				readsSubquery = true
				break
			}
		}
		if !readsSubquery {
			shape.sources++
		}
	}
	return shape
}

type changeOp int

const (
	opUpdate changeOp = iota
	opDelete
	opInsert
)

// step is one statement of an apply, with its bound values.
type step struct {
	// 1-based index of the change, for messages.
	row    int
	op     changeOp
	sql    string
	params []any
}

func planChanges(target model.EditTarget, changes []model.RowChange) ([]step, error) {
	table := quoteIdent(target.Table)
	if target.Schema != nil {
		table = quoteIdent(*target.Schema) + "." + table
	}
	steps := make([]step, 0, len(changes))
	for i, change := range changes {
		var params []any
		var op changeOp
		var sql string
		switch change.Op {
		case model.OpUpdate:
			if len(change.Values) == 0 {
				// Nothing to save for this row.
				continue
			}
			sets := make([]string, 0, len(change.Values))
			for _, v := range change.Values {
				column, err := targetColumn(target, v.Column)
				if err != nil {
					return nil, err
				}
				sets = append(sets, quoteIdent(column.Name)+" = ?")
				value, err := toValue(v.Value, column.TypeName)
				if err != nil {
					return nil, err
				}
				params = append(params, value)
			}
			cond, err := keyCondition(target, change.Key, &params)
			if err != nil {
				return nil, err
			}
			op, sql = opUpdate, "UPDATE "+table+" SET "+strings.Join(sets, ", ")+" WHERE "+cond
		case model.OpDelete:
			cond, err := keyCondition(target, change.Key, &params)
			if err != nil {
				return nil, err
			}
			op, sql = opDelete, "DELETE FROM "+table+" WHERE "+cond
		case model.OpInsert:
			if len(change.Values) == 0 {
				op, sql = opInsert, "INSERT INTO "+table+" DEFAULT VALUES"
				break
			}
			names := make([]string, 0, len(change.Values))
			for _, v := range change.Values {
				column, err := targetColumn(target, v.Column)
				if err != nil {
					return nil, err
				}
				names = append(names, quoteIdent(column.Name))
				value, err := toValue(v.Value, column.TypeName)
				if err != nil {
					return nil, err
				}
				params = append(params, value)
			}
			marks := strings.TrimSuffix(strings.Repeat("?, ", len(names)), ", ")
			op, sql = opInsert, "INSERT INTO "+table+" ("+strings.Join(names, ", ")+") VALUES ("+marks+")"
		default:
			return nil, apperr.Invalidf("Unknown change %q.", change.Op)
		}
		steps = append(steps, step{row: i + 1, op: op, sql: sql, params: params})
	}
	return steps, nil
}

func targetColumn(target model.EditTarget, index int) (*model.EditColumn, error) {
	if index >= 0 && index < len(target.Columns) && target.Columns[index] != nil {
		return target.Columns[index], nil
	}
	return nil, apperr.Invalidf("Result column %d is not a table column and cannot be edited.", index+1)
}

func keyCondition(target model.EditTarget, key []*string, params *[]any) (string, error) {
	if len(key) != len(target.Key) {
		return "", apperr.Invalidf("The row key does not match the key columns of the result.")
	}
	parts := make([]string, 0, len(key))
	for i, index := range target.Key {
		column, err := targetColumn(target, index)
		if err != nil {
			return "", err
		}
		name := quoteIdent(column.Name)
		if key[i] == nil {
			parts = append(parts, name+" IS NULL")
			continue
		}
		parts = append(parts, name+" = ?")
		value, err := toValue(key[i], column.TypeName)
		if err != nil {
			return "", err
		}
		*params = append(*params, value)
	}
	return strings.Join(parts, " AND "), nil
}

func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	// Every value is converted before anything runs.
	steps, err := planChanges(req.Target, req.Changes)
	if err != nil {
		return nil, err
	}
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	autocommit := s.TxState().Autocommit
	started := time.Now()
	result, err := s.applySteps(steps, autocommit)
	inTransaction := !s.conn.GetAutocommit()
	s.setInTransaction(inTransaction)
	if err != nil {
		return nil, err
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.InTransaction = inTransaction
	return result, nil
}

// applySteps runs the steps as one unit. Outside a transaction it opens one:
// with autocommit it commits, in manual mode it stays open, as for user
// statements. Inside an open transaction a savepoint undoes a failed batch
// and keeps earlier work.
func (s *Session) applySteps(steps []step, autocommit bool) (*model.ApplyResult, error) {
	result := &model.ApplyResult{}
	if s.conn.GetAutocommit() {
		begin := "BEGIN"
		if autocommit {
			begin = "BEGIN IMMEDIATE"
		}
		if err := s.conn.Exec(begin); err != nil {
			return nil, mapError(err, "")
		}
		err := s.runSteps(steps, result)
		if err == nil && autocommit {
			if e := s.conn.Exec("COMMIT"); e != nil {
				err = mapError(e, "")
			}
		}
		if err != nil {
			if !s.conn.GetAutocommit() {
				s.clearInterrupt()
				_ = s.conn.Exec("ROLLBACK")
			}
			return nil, err
		}
		return result, nil
	}
	if err := s.conn.Exec("SAVEPOINT lq_apply"); err != nil {
		return nil, mapError(err, "")
	}
	err := s.runSteps(steps, result)
	if err != nil {
		s.clearInterrupt()
		_ = s.conn.Exec("ROLLBACK TO lq_apply")
	}
	released := s.conn.Exec("RELEASE lq_apply")
	if err != nil {
		return nil, err
	}
	if released != nil {
		return nil, mapError(released, "")
	}
	return result, nil
}

func (s *Session) runSteps(steps []step, result *model.ApplyResult) error {
	for _, st := range steps {
		changed, err := s.execStep(st)
		if err != nil {
			e := *mapError(err, st.sql)
			// The position would point into SQL the user never saw.
			e.Position = nil
			if e.Kind == apperr.Database {
				e.Message = fmt.Sprintf("Row %d was not saved: %s", st.row, e.Message)
			}
			return &e
		}
		switch {
		case st.op == opInsert:
			result.Inserted += uint64(changed)
		case changed != 1:
			why := ""
			if changed == 0 {
				why = " (changed or removed by someone else)"
			}
			return apperr.Newf(apperr.Database, "Row %d was not saved: %d rows matched its key%s.", st.row, changed, why)
		case st.op == opUpdate:
			result.Updated++
		default:
			result.Deleted++
		}
	}
	return nil
}

func (s *Session) execStep(st step) (int64, error) {
	stmt, _, err := s.conn.Prepare(st.sql)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for i, p := range st.params {
		if err := bind(stmt, i+1, p); err != nil {
			return 0, err
		}
	}
	if err := stmt.Exec(); err != nil {
		return 0, err
	}
	return s.conn.Changes(), nil
}

func bind(stmt *sqlite3.Stmt, param int, value any) error {
	switch v := value.(type) {
	case nil:
		return stmt.BindNull(param)
	case int64:
		return stmt.BindInt64(param, v)
	case float64:
		return stmt.BindFloat(param, v)
	case string:
		return stmt.BindText(param, v)
	case []byte:
		return stmt.BindBlob(param, v)
	}
	return apperr.Internalf("cannot bind %T", value)
}
