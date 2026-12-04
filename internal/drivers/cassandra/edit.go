package cassandra

import (
	"context"
	"strings"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// editable says whether the rows of a result can be edited: a SELECT on one
// table whose columns include its whole primary key. An empty reason comes
// with a target.
func (s *Session) editable(ctx context.Context, sql string, isSelect bool, origins []resultColumn) (*model.EditTarget, string) {
	if !isSelect {
		return nil, "Only the rows of a SELECT can be edited."
	}
	if len(origins) == 0 {
		return nil, "The result has no columns."
	}
	first := origins[0]
	for _, c := range origins {
		if c.keyspace != first.keyspace || c.table != first.table {
			return nil, "The result does not come from a single table."
		}
	}
	if isSystem(first.keyspace) {
		return nil, "System tables are read-only."
	}
	if hasAlias(sql) {
		return nil, "Columns with an alias (AS) cannot be matched to the table."
	}
	meta, err := s.tableMeta(ctx, first.keyspace, first.table)
	if err != nil {
		return nil, "The table's key could not be read."
	}
	if meta.view {
		return nil, "Materialized views cannot be edited."
	}
	for _, c := range meta.columns {
		if c.TypeName == "counter" {
			return nil, "Counter tables cannot be edited in the grid."
		}
	}
	key := []int{}
	var missing []string
	for _, c := range meta.columns {
		if !c.PrimaryKey {
			continue
		}
		found := -1
		for i, o := range origins {
			if o.name == c.Name {
				found = i
				break
			}
		}
		if found >= 0 {
			key = append(key, found)
		} else {
			missing = append(missing, quoteName(c.Name))
		}
	}
	if len(key) == 0 && len(missing) == 0 {
		return nil, "The table has no primary key."
	}
	if len(missing) > 0 {
		return nil, "The result must include the whole primary key (missing " + strings.Join(missing, ", ") + ")."
	}
	columns := make([]*model.EditColumn, len(origins))
	for i, o := range origins {
		for _, c := range meta.columns {
			if c.Name == o.name {
				columns[i] = &model.EditColumn{Name: c.Name, TypeName: c.TypeName}
				break
			}
		}
	}
	keyspace := first.keyspace
	return &model.EditTarget{Schema: &keyspace, Table: first.table, Columns: columns, Key: key}, ""
}

func (s *Session) tableMeta(ctx context.Context, keyspace, table string) (*tableMeta, error) {
	id := [2]string{keyspace, table}
	if m := s.tables[id]; m != nil {
		return m, nil
	}
	columns, err := s.listColumns(ctx, keyspace, table)
	if err != nil {
		return nil, err
	}
	views, err := s.fetch(ctx, "SELECT view_name FROM system_schema.views WHERE keyspace_name = "+lit(keyspace)+
		" AND view_name = "+lit(table))
	if err != nil {
		return nil, err
	}
	meta := &tableMeta{columns: columns, view: len(views.rows) > 0}
	s.tables[id] = meta
	return meta, nil
}

// ApplyChanges saves the grid's changes as one logged batch, which
// Cassandra applies completely or not at all. CQL writes are upserts, so an
// UPDATE or DELETE whose row was removed meanwhile does not fail: the
// counts are the statements sent. There is no transaction to join.
func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	statements, result, err := planChanges(&req.Target, req.Changes)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	var sql string
	switch len(statements) {
	case 0:
		return result, nil
	case 1:
		sql = statements[0]
	default:
		sql = "BEGIN BATCH\n" + strings.Join(statements, ";\n") + ";\nAPPLY BATCH"
	}
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err := s.run(opCtx, sql, 0); err != nil {
		return nil, err
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	return result, nil
}

func planChanges(target *model.EditTarget, changes []model.RowChange) ([]string, *model.ApplyResult, error) {
	table := quoteName(target.Table)
	if target.Schema != nil {
		table = quoteName(*target.Schema) + "." + table
	}
	keyColumns := make([]*model.EditColumn, len(target.Key))
	for i, k := range target.Key {
		c, err := columnAt(target, k)
		if err != nil {
			return nil, nil, err
		}
		keyColumns[i] = c
	}
	condition := func(key []*string) (string, error) {
		if len(key) != len(keyColumns) {
			return "", apperr.Invalidf("The row's key is incomplete.")
		}
		parts := make([]string, len(key))
		for i, c := range keyColumns {
			if key[i] == nil {
				return "", apperr.Invalidf("The key column %s is empty.", c.Name)
			}
			parts[i] = quoteName(c.Name) + " = " + CQLLiteral(c.TypeName, key[i])
		}
		return strings.Join(parts, " AND "), nil
	}
	var statements []string
	result := &model.ApplyResult{}
	for _, change := range changes {
		switch change.Op {
		case model.OpUpdate:
			if len(change.Values) == 0 {
				continue
			}
			sets := make([]string, 0, len(change.Values))
			for _, v := range change.Values {
				c, err := columnAt(target, v.Column)
				if err != nil {
					return nil, nil, err
				}
				for _, k := range keyColumns {
					if k.Name == c.Name {
						return nil, nil, apperr.Invalidf("%s is part of the primary key, which CQL cannot update. "+
							"Delete the row and insert it again.", c.Name)
					}
				}
				sets = append(sets, quoteName(c.Name)+" = "+CQLLiteral(c.TypeName, v.Value))
			}
			where, err := condition(change.Key)
			if err != nil {
				return nil, nil, err
			}
			statements = append(statements, "UPDATE "+table+" SET "+strings.Join(sets, ", ")+" WHERE "+where)
			result.Updated++
		case model.OpDelete:
			where, err := condition(change.Key)
			if err != nil {
				return nil, nil, err
			}
			statements = append(statements, "DELETE FROM "+table+" WHERE "+where)
			result.Deleted++
		case model.OpInsert:
			if len(change.Values) == 0 {
				return nil, nil, apperr.Invalidf("Enter a value for the new row.")
			}
			names := make([]string, len(change.Values))
			literals := make([]string, len(change.Values))
			for i, v := range change.Values {
				c, err := columnAt(target, v.Column)
				if err != nil {
					return nil, nil, err
				}
				names[i] = quoteName(c.Name)
				literals[i] = CQLLiteral(c.TypeName, v.Value)
			}
			statements = append(statements, "INSERT INTO "+table+" ("+strings.Join(names, ", ")+") VALUES ("+
				strings.Join(literals, ", ")+")")
			result.Inserted++
		default:
			return nil, nil, apperr.Invalidf("Unknown change %q.", change.Op)
		}
	}
	return statements, result, nil
}

func columnAt(target *model.EditTarget, index int) (*model.EditColumn, error) {
	if index >= 0 && index < len(target.Columns) && target.Columns[index] != nil {
		return target.Columns[index], nil
	}
	return nil, apperr.Invalidf("Column %d is not a column of the table and cannot be saved.", index+1)
}

// hasAlias is true when the text has the word AS outside strings, quoted
// names and comments.
func hasAlias(sql string) bool {
	b := sql
	found := false
	var word strings.Builder
	flush := func() {
		if strings.EqualFold(word.String(), "as") {
			found = true
		}
		word.Reset()
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '\'' || c == '"':
			flush()
			i++
			for i < len(b) {
				if b[i] == c {
					if i+1 < len(b) && b[i+1] == c {
						i++
					} else {
						break
					}
				}
				i++
			}
		case c == '$' && i+1 < len(b) && b[i+1] == '$':
			flush()
			if p := strings.Index(b[i+2:], "$$"); p >= 0 {
				i = i + 2 + p + 1
			} else {
				i = len(b)
			}
		case (c == '-' && i+1 < len(b) && b[i+1] == '-') || (c == '/' && i+1 < len(b) && b[i+1] == '/'):
			flush()
			for i < len(b) && b[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			flush()
			if p := strings.Index(b[i+2:], "*/"); p >= 0 {
				i = i + 2 + p + 1
			} else {
				i = len(b)
			}
		case isWordByte(c):
			word.WriteByte(c)
		default:
			flush()
		}
	}
	flush()
	return found
}
