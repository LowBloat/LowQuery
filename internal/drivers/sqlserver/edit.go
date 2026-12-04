package sqlserver

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

const onlyTableRows = "Read-only: only rows from a table can be edited."

// describeSQL describes the first result set of @P1 in browse mode (base
// tables, hidden key columns) and lists the unique keys of the tables it
// reads, in one call. Describe errors come back as rows, not as raised
// errors. A transaction opened only by this call (manual-commit mode) is
// ended here.
const describeSQL = `DECLARE @lq_tc int = @@TRANCOUNT;
DECLARE @lq_d TABLE (ord int, hidden bit, other_db bit, sch nvarchar(128), tab nvarchar(128),
                     col nvarchar(128), type_name nvarchar(256), computed bit, err nvarchar(4000));
INSERT INTO @lq_d
SELECT column_ordinal, is_hidden,
       CASE WHEN source_server IS NOT NULL OR source_database <> DB_NAME() THEN 1 ELSE 0 END,
       source_schema, source_table, source_column,
       COALESCE(system_type_name, CASE WHEN user_type_schema = N'sys' THEN user_type_name END),
       is_computed_column, error_message
FROM sys.dm_exec_describe_first_result_set(@P1, NULL, 1);
SELECT hidden, other_db, sch, tab, col, type_name, computed, err FROM @lq_d ORDER BY ord;
SELECT o.sch, o.tab, i.index_id, i.is_primary_key, c.name, c.is_nullable
FROM (SELECT DISTINCT sch, tab FROM @lq_d WHERE tab IS NOT NULL AND other_db = 0) o
JOIN sys.indexes i ON i.object_id = OBJECT_ID(QUOTENAME(o.sch) + N'.' + QUOTENAME(o.tab))
JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
 AND ic.key_ordinal > 0
JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
WHERE i.is_unique = 1 AND i.has_filter = 0 AND i.is_disabled = 0 AND i.is_hypothetical = 0
ORDER BY o.sch, o.tab, i.is_primary_key DESC, i.index_id, ic.key_ordinal;
IF @@TRANCOUNT > @lq_tc COMMIT TRAN;`

// described is one result column as the server describes it.
type described struct {
	// hidden: a key column added by browse mode, not part of the result.
	hidden bool
	// otherDB: comes from another database or a linked server.
	otherDB  bool
	schema   *string
	table    *string
	column   *string
	typeName *string
	computed bool
	err      *string
}

// keyPart is one column of a unique index of a source table.
type keyPart struct {
	schema   string
	table    string
	index    int64
	primary  bool
	column   string
	nullable bool
}

// detectEdit decides whether the rows of a result can be edited: the
// server describes the query and reports the source table's unique keys.
// Any failure only makes the result read-only; an empty reason comes with
// a target.
func (s *Session) detectEdit(sql string, columns int, state after) (*model.EditTarget, string) {
	if !rowLimitApplies(sql) {
		return nil, onlyTableRows
	}
	for _, w := range sqlWords(sql) {
		if w == "UNION" || w == "EXCEPT" || w == "INTERSECT" {
			return nil, "Read-only: the result combines several queries."
		}
	}
	if state.xactState == -1 {
		return nil, "Read-only: the transaction must be rolled back first."
	}
	sets, err := fetchAll(context.Background(), s.conn, describeSQL, &sql)
	if err != nil {
		// Only marks the session broken when the stream failed.
		s.fail(err, "", false)
		return nil, onlyTableRows
	}
	var desc []described
	var keys []keyPart
	if len(sets) > 0 {
		for _, r := range sets[0] {
			desc = append(desc, described{
				hidden:   flag(r, 0),
				otherDB:  flag(r, 1),
				schema:   cell(r, 2),
				table:    cell(r, 3),
				column:   cell(r, 4),
				typeName: cell(r, 5),
				computed: flag(r, 6),
				err:      cell(r, 7),
			})
		}
	}
	if len(sets) > 1 {
		for _, r := range sets[1] {
			index, _ := strconv.ParseInt(cellText(r, 2), 10, 64)
			keys = append(keys, keyPart{
				schema:   cellText(r, 0),
				table:    cellText(r, 1),
				index:    index,
				primary:  flag(r, 3),
				column:   cellText(r, 4),
				nullable: flag(r, 5),
			})
		}
	}
	return editTarget(desc, keys, columns)
}

func eq(p *string, v string) bool { return p != nil && *p == v }

// editTarget finds the table behind a result, or says why its rows cannot
// be edited.
func editTarget(desc []described, keys []keyPart, resultColumns int) (*model.EditTarget, string) {
	for _, c := range desc {
		if c.err != nil {
			return nil, onlyTableRows
		}
	}
	var visible []described
	for _, c := range desc {
		if !c.hidden {
			visible = append(visible, c)
		}
	}
	if len(visible) == 0 || len(visible) != resultColumns {
		return nil, onlyTableRows
	}
	var schema, table string
	found := false
	for _, c := range visible {
		if c.schema == nil || c.table == nil || c.column == nil {
			continue
		}
		if c.otherDB {
			return nil, "Read-only: the table is in another database."
		}
		if !found {
			schema, table, found = *c.schema, *c.table, true
		} else if *c.schema != schema || *c.table != table {
			return nil, "Read-only: the result combines columns from several tables."
		}
	}
	if !found {
		return nil, onlyTableRows
	}
	ofTable := func(c described) bool { return eq(c.schema, schema) && eq(c.table, table) }

	// Plain, writable columns of the table; a repeated column is edited
	// through its first occurrence only.
	columns := make([]*model.EditColumn, 0, len(visible))
	var seen []string
	for _, c := range visible {
		var editable *model.EditColumn
		if c.column != nil && c.typeName != nil && ofTable(c) && !c.computed && !slices.Contains(seen, *c.column) {
			if _, err := valueExpr(*c.typeName, 1); err == nil {
				seen = append(seen, *c.column)
				editable = &model.EditColumn{Name: *c.column, TypeName: *c.typeName}
			}
		}
		columns = append(columns, editable)
	}

	// Unique indexes of the table, in the order the server listed them
	// (primary key first).
	type candidate struct {
		primary bool
		parts   []keyPart
	}
	var candidates []candidate
	for _, k := range keys {
		if k.schema != schema || k.table != table {
			continue
		}
		if n := len(candidates); n > 0 && candidates[n-1].parts[0].index == k.index {
			candidates[n-1].parts = append(candidates[n-1].parts, k)
		} else {
			candidates = append(candidates, candidate{primary: k.primary, parts: []keyPart{k}})
		}
	}
	primary := false
	for _, c := range candidates {
		primary = primary || c.primary
	}
	kept := candidates[:0]
	for _, c := range candidates {
		if primary {
			if c.primary {
				kept = append(kept, c)
			}
			continue
		}
		notNull := true
		for _, k := range c.parts {
			notNull = notNull && !k.nullable
		}
		if notNull {
			kept = append(kept, c)
		}
	}
	candidates = kept
	if len(candidates) == 0 {
		return nil, fmt.Sprintf("Read-only: table %s has no primary key.", table)
	}
	for _, c := range candidates {
		key := make([]int, 0, len(c.parts))
		for _, k := range c.parts {
			pos := slices.IndexFunc(columns, func(col *model.EditColumn) bool { return col != nil && col.Name == k.column })
			if pos < 0 {
				key = nil
				break
			}
			key = append(key, pos)
		}
		if key == nil {
			continue
		}
		// A key shown twice, or one browse mode had to add, means the table
		// appears more than once (a self join): rows would be ambiguous.
		for _, k := range c.parts {
			shown := 0
			for _, v := range visible {
				if ofTable(v) && eq(v.column, k.column) {
					shown++
				}
			}
			added := false
			for _, d := range desc {
				if d.hidden && ofTable(d) && eq(d.column, k.column) {
					added = true
				}
			}
			if shown > 1 || added {
				return nil, fmt.Sprintf("Read-only: the result shows table %s more than once.", table)
			}
		}
		sch := schema
		return &model.EditTarget{Schema: &sch, Table: table, Columns: columns, Key: key}, ""
	}
	names := make([]string, len(candidates[0].parts))
	for i, k := range candidates[0].parts {
		names[i] = k.column
	}
	what := "key"
	if primary {
		what = "primary key"
	}
	return nil, fmt.Sprintf("Read-only: add the %s columns (%s) to the query to edit rows.", what, strings.Join(names, ", "))
}

// parseType returns the base name (lowercase) and arguments of a type such
// as decimal(10,2); ok is false when the text is not a plain type name.
func parseType(typeName string) (base string, args []string, ok bool) {
	t := strings.TrimSpace(typeName)
	rest := ""
	hasArgs := false
	if i := strings.IndexByte(t, '('); i >= 0 {
		base, rest, hasArgs = strings.TrimSpace(t[:i]), t[i+1:], true
		var found bool
		rest, found = strings.CutSuffix(rest, ")")
		if !found {
			return "", nil, false
		}
	} else {
		base = t
	}
	if base == "" {
		return "", nil, false
	}
	for _, c := range base {
		if c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return "", nil, false
		}
	}
	if hasArgs {
		for _, p := range strings.Split(rest, ",") {
			p = strings.ToLower(strings.TrimSpace(p))
			if p != "max" && (p == "" || strings.Trim(p, "0123456789") != "") {
				return "", nil, false
			}
			args = append(args, p)
		}
	}
	return strings.ToLower(base), args, true
}

func isBinaryType(base string) bool {
	switch base {
	case "binary", "varbinary", "image", "hierarchyid", "geometry", "geography":
		return true
	}
	return false
}

// valueExpr is the SQL that converts parameter @P{n} (text in the driver's
// display format) to the column type. Styles are explicit, so DATEFORMAT and
// LANGUAGE never change the result.
func valueExpr(typeName string, n int) (string, error) {
	unsupported := apperr.Invalidf("Columns of type %s cannot be edited.", typeName)
	base, args, ok := parseType(typeName)
	if !ok {
		return "", unsupported
	}
	ty := base
	if len(args) > 0 {
		ty = base + "(" + strings.Join(args, ",") + ")"
	}
	p := "@P" + strconv.Itoa(n)
	switch base {
	// Plain-text forms of these types do not depend on session settings;
	// bit takes true/false or 1/0.
	case "bit", "tinyint", "smallint", "int", "bigint", "decimal", "numeric", "money",
		"smallmoney", "float", "real", "uniqueidentifier", "time":
		return "CAST(" + p + " AS " + ty + ")", nil
	// ODBC canonical (yyyy-mm-dd hh:mi:ss.fffffff [+hh:mm]).
	case "date", "datetime", "datetime2", "smalldatetime", "datetimeoffset":
		return "CONVERT(" + ty + ", " + p + ", 121)", nil
	// The nvarchar parameter converts to the column on assignment.
	case "char", "varchar", "text", "nchar", "nvarchar", "ntext", "sysname", "xml":
		return p, nil
	// Style 1: 0x-prefixed hexadecimal.
	case "binary", "varbinary":
		return "CONVERT(" + ty + ", " + p + ", 1)", nil
	case "image":
		return "CONVERT(varbinary(max), " + p + ", 1)", nil
	case "hierarchyid", "geometry", "geography":
		return "CAST(CONVERT(varbinary(max), " + p + ", 1) AS " + ty + ")", nil
	}
	// timestamp/rowversion, sql_variant, user CLR types.
	return "", unsupported
}

type changeOp int

const (
	opUpdate changeOp = iota
	opDelete
	opInsert
)

// changeSQL is one statement of an apply with its parameters (@P1...).
type changeSQL struct {
	op     changeOp
	sql    string
	params []*string
}

func targetColumn(target *model.EditTarget, index int) (*model.EditColumn, error) {
	if index >= 0 && index < len(target.Columns) && target.Columns[index] != nil {
		return target.Columns[index], nil
	}
	return nil, apperr.Invalidf("Column %d of the result cannot be edited.", index+1)
}

// bind adds a value as a parameter and returns the expression that
// converts it.
func bind(params *[]*string, column *model.EditColumn, value *string) (string, error) {
	if value != nil {
		if base, _, ok := parseType(column.TypeName); ok && isBinaryType(base) && strings.Contains(*value, previewMark) {
			return "", apperr.Invalidf("This value is only a preview and cannot be saved.")
		}
	}
	*params = append(*params, value)
	return valueExpr(column.TypeName, len(*params))
}

func whereKey(target *model.EditTarget, key []*string, params *[]*string) (string, error) {
	if len(key) != len(target.Key) {
		return "", apperr.Invalidf("The row key does not match the result.")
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
		expr, err := bind(params, column, key[i])
		if err != nil {
			return "", err
		}
		parts = append(parts, name+" = "+expr)
	}
	return strings.Join(parts, " AND "), nil
}

type assignment struct {
	column *model.EditColumn
	value  *string
}

// assignments are the edited values by table column, the last one winning.
func assignments(target *model.EditTarget, values []model.CellValue) ([]assignment, error) {
	var out []assignment
	for _, v := range values {
		column, err := targetColumn(target, v.Column)
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(out, func(a assignment) bool { return a.column.Name == column.Name }); i >= 0 {
			out[i].value = v.Value
		} else {
			out = append(out, assignment{column, v.Value})
		}
	}
	return out, nil
}

// buildChange writes the statement of one grid change; nil for an update
// with nothing to set.
func buildChange(target *model.EditTarget, change model.RowChange, identity []string) (*changeSQL, error) {
	table := qualified(target.Schema, target.Table)
	var params []*string
	switch change.Op {
	case model.OpUpdate:
		values, err := assignments(target, change.Values)
		if err != nil {
			return nil, err
		}
		if len(values) == 0 {
			return nil, nil
		}
		sets := make([]string, 0, len(values))
		for _, a := range values {
			if slices.Contains(identity, a.column.Name) {
				return nil, apperr.Invalidf("Column %s is an identity column and cannot be changed.", a.column.Name)
			}
			expr, err := bind(&params, a.column, a.value)
			if err != nil {
				return nil, err
			}
			sets = append(sets, quoteIdent(a.column.Name)+" = "+expr)
		}
		filter, err := whereKey(target, change.Key, &params)
		if err != nil {
			return nil, err
		}
		return &changeSQL{op: opUpdate, sql: "UPDATE " + table + " SET " + strings.Join(sets, ", ") + " WHERE " + filter, params: params}, nil
	case model.OpDelete:
		filter, err := whereKey(target, change.Key, &params)
		if err != nil {
			return nil, err
		}
		return &changeSQL{op: opDelete, sql: "DELETE FROM " + table + " WHERE " + filter, params: params}, nil
	case model.OpInsert:
		values, err := assignments(target, change.Values)
		if err != nil {
			return nil, err
		}
		var names, exprs []string
		for _, a := range values {
			if slices.Contains(identity, a.column.Name) {
				if a.value == nil {
					continue
				}
				return nil, apperr.Invalidf("Column %s is an identity column: leave it empty so the server numbers the row (an explicit value needs IDENTITY_INSERT).", a.column.Name)
			}
			expr, err := bind(&params, a.column, a.value)
			if err != nil {
				return nil, err
			}
			exprs = append(exprs, expr)
			names = append(names, quoteIdent(a.column.Name))
		}
		sql := "INSERT INTO " + table + " DEFAULT VALUES"
		if len(names) > 0 {
			sql = "INSERT INTO " + table + " (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(exprs, ", ") + ")"
		}
		return &changeSQL{op: opInsert, sql: sql, params: params}, nil
	}
	return nil, apperr.Invalidf("Unknown change %q.", change.Op)
}

// ApplyChanges applies grid edits as one unit. With no transaction open,
// they run in one that commits (autocommit) or stays open (manual commit).
// Inside an open transaction they run after a savepoint, so a failure undoes
// only them.
func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	target := &req.Target
	table := qualified(target.Schema, target.Table)
	autocommit := s.TxState().Autocommit
	started := time.Now()

	// State, identity columns, and the transaction or savepoint in one
	// trip. Sent as a plain batch: BEGIN TRAN inside sp_executesql would
	// change the transaction count of the call.
	start := `DECLARE @lq_tc int = @@TRANCOUNT, @lq_xs int = XACT_STATE();
             SELECT @lq_tc, @lq_xs;
             SELECT name FROM sys.identity_columns WHERE object_id = OBJECT_ID(` + nstr(table) + `);
             IF @lq_xs = 1 SAVE TRAN lq_apply;
             ELSE IF @lq_xs = 0 AND @@TRANCOUNT = 0 BEGIN TRAN;`
	sets, err := fetchAll(opCtx, s.conn, start)
	if err != nil {
		return nil, s.callErr(err)
	}
	var stateRows [][]*string
	if len(sets) > 0 {
		stateRows = sets[0]
	}
	trancount, xactState := intAt(stateRows, 0), intAt(stateRows, 1)
	if xactState == -1 {
		return nil, doomed()
	}
	var identity []string
	if len(sets) > 1 {
		for _, r := range sets[1] {
			if v := cell(r, 0); v != nil {
				identity = append(identity, *v)
			}
		}
	}
	// Whether this call opened the transaction (or the implicit one).
	fresh := trancount == 0

	result, outcome := s.runChanges(opCtx, req, identity)
	var end string
	switch {
	// A commit that cannot complete is rolled back and reported.
	case outcome == nil && fresh && autocommit:
		end = `DECLARE @lq_ok int = 1;
                 WHILE @@TRANCOUNT > 0 AND XACT_STATE() = 1 COMMIT TRAN;
                 IF @@TRANCOUNT > 0 BEGIN SET @lq_ok = 0; ROLLBACK TRAN; END;
                 SELECT @@TRANCOUNT, XACT_STATE(), @lq_ok`
	case outcome == nil:
		end = "SELECT @@TRANCOUNT, XACT_STATE(), 1"
	// Everything since the start belongs to this call.
	case fresh:
		end = "IF @@TRANCOUNT > 0 ROLLBACK TRAN; SELECT @@TRANCOUNT, XACT_STATE(), 0"
	default:
		end = `IF XACT_STATE() = 1 ROLLBACK TRAN lq_apply;
                 SELECT @@TRANCOUNT, XACT_STATE(), 0`
	}
	// Transaction count, XACT_STATE() and whether the commit completed. The
	// end runs even when the call was cancelled.
	var endRows [][]*string
	ended := false
	if !s.broken.Load() {
		rows, err := fetch(context.Background(), s.conn, end)
		if err != nil {
			e := s.fail(err, "", false)
			if outcome == nil {
				return nil, e
			}
		} else {
			endRows, ended = rows, true
		}
	}
	if ended {
		s.setInTransaction(intAt(endRows, 0) > 0)
	}
	if outcome != nil {
		if ended && intAt(endRows, 1) == -1 {
			e := *outcome
			e.Hint = "The transaction can no longer be committed; roll it back."
			return nil, &e
		}
		return nil, outcome
	}
	if ended && intAt(endRows, 2) == 0 {
		return nil, apperr.New(apperr.Database, "The changes could not be committed and were rolled back.")
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	result.InTransaction = s.TxState().InTransaction
	return result, nil
}

// runChanges runs every change; it stops at the first failure.
func (s *Session) runChanges(ctx context.Context, req model.ApplyRequest, identity []string) (*model.ApplyResult, *apperr.Error) {
	statements := make([]*changeSQL, len(req.Changes))
	for i, c := range req.Changes {
		st, err := buildChange(&req.Target, c, identity)
		if err != nil {
			return nil, apperr.From(err)
		}
		statements[i] = st
	}
	result := &model.ApplyResult{}
	for i, st := range statements {
		if st == nil {
			continue
		}
		row := i + 1
		sets, err := fetchAll(ctx, s.conn, st.sql+";\nSELECT ROWCOUNT_BIG();", st.params...)
		if err != nil {
			e := s.callErr(err)
			if e.Kind != apperr.Cancelled {
				c := *e
				c.Position = nil
				c.Detail = fmt.Sprintf("Row %d was not saved.", row)
				e = &c
			}
			return nil, e
		}
		var count int64
		if len(sets) > 0 {
			count = intAt(sets[len(sets)-1], 0)
		}
		switch st.op {
		case opInsert:
			result.Inserted++
		default:
			if count != 1 {
				why := fmt.Sprintf("%d rows matched its key", count)
				if count == 0 {
					why = "0 rows matched its key (changed or removed by someone else)"
				}
				return nil, apperr.Newf(apperr.Database, "Row %d was not saved: %s.", row, why)
			}
			if st.op == opUpdate {
				result.Updated++
			} else {
				result.Deleted++
			}
		}
	}
	return result, nil
}
