package transfer

// Catalog facts exports and imports need beyond what the tree shows:
// generated columns (never inserted), identity columns (inserted with their
// values, then the generator moved past them) and foreign keys (tables in
// dependency order). Cassandra has none of the three, and ClickHouse only the
// first: the answers are empty.

import (
	"context"
	"fmt"
	"slices"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func catalogRows(ctx context.Context, s drivers.Session, sql string) ([]model.Row, error) {
	r, err := s.Execute(ctx, model.ExecRequest{SQL: sql, MaxRows: 0})
	if err != nil {
		return nil, err
	}
	return r.Rows, nil
}

// generatedColumns returns the columns the database computes (generated,
// virtual, rowversion): an INSERT cannot set them. ClickHouse's EPHEMERAL
// columns, which only feed other columns and cannot be read, count too.
func generatedColumns(ctx context.Context, s drivers.Session, schema, table string) (map[string]bool, error) {
	e := s.Engine()
	var sql string
	switch e {
	case model.Postgres:
		sql = fmt.Sprintf(`SELECT a.attname::text FROM pg_attribute a
             WHERE a.attrelid = to_regclass(%s) AND a.attnum > 0 AND NOT a.attisdropped
               AND COALESCE(to_jsonb(a) ->> 'attgenerated', '') <> ''`,
			text(e, qualified(e, schema, table)))
	case model.MySQL, model.MariaDB:
		sql = fmt.Sprintf(`SELECT COLUMN_NAME FROM information_schema.COLUMNS
             WHERE TABLE_SCHEMA = %s AND TABLE_NAME = %s
               AND (EXTRA LIKE '%%VIRTUAL GENERATED%%' OR EXTRA LIKE '%%STORED GENERATED%%'
                    OR EXTRA LIKE '%%PERSISTENT%%')`,
			text(e, schema), text(e, table))
	case model.SQLServer:
		sql = fmt.Sprintf(`SELECT name FROM sys.columns
             WHERE object_id = OBJECT_ID(%s) AND (is_computed = 1 OR system_type_id = 189)`,
			text(e, qualified(e, schema, table)))
	case model.Oracle:
		sql = fmt.Sprintf(`SELECT column_name FROM all_tab_cols
             WHERE owner = %s AND table_name = %s AND virtual_column = 'YES'`,
			text(e, schema), text(e, table))
	case model.SQLite:
		sql = fmt.Sprintf("SELECT name FROM pragma_table_xinfo(%s, %s) WHERE hidden IN (2, 3)",
			text(e, table), text(e, schema))
	case model.ClickHouse:
		sql = fmt.Sprintf(`SELECT name FROM system.columns
             WHERE database = %s AND table = %s
               AND default_kind IN ('MATERIALIZED', 'ALIAS', 'EPHEMERAL')`,
			text(e, schema), text(e, table))
	default:
		// Redis; CQL has no generated columns (counters are written by UPDATE).
		return map[string]bool{}, nil
	}
	rows, err := catalogRows(ctx, s, sql)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range rows {
		if len(r) > 0 && r[0] != nil {
			out[*r[0]] = true
		}
	}
	return out, nil
}

// ownRows returns which tables of a ClickHouse database keep rows of their
// own that can be read. The others (Distributed, Merge, Buffer, Kafka, URL,
// MySQL...) show the rows of somewhere else: exporting them would repeat
// rows, or take messages from a queue.
func ownRows(ctx context.Context, s drivers.Session, schema string) (map[string]bool, error) {
	e := s.Engine()
	// has_own_data says whether the table writes to disk: Distributed does (its
	// queue), Memory and KeeperMap do not. A Set only answers IN.
	rows, err := catalogRows(ctx, s, "SELECT name FROM system.tables WHERE database = "+text(e, schema)+
		" AND (has_own_data AND engine NOT IN ('Distributed', 'Set') OR engine IN ('Memory', 'KeeperMap'))")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range rows {
		if len(r) > 0 && r[0] != nil {
			out[*r[0]] = true
		}
	}
	return out, nil
}

// identity is an identity or serial column and what keeps its next value.
type identity struct {
	column string
	// PostgreSQL: the sequence; Oracle: ALWAYS or BY DEFAULT.
	detail string
}

func identityColumns(ctx context.Context, s drivers.Session, schema, table string) ([]identity, error) {
	e := s.Engine()
	q := qualified(e, schema, table)
	var sql string
	switch e {
	case model.Postgres:
		t := text(e, q)
		sql = fmt.Sprintf(`SELECT a.attname::text, pg_get_serial_sequence(%[1]s, a.attname)
             FROM pg_attribute a
             WHERE a.attrelid = to_regclass(%[1]s) AND a.attnum > 0 AND NOT a.attisdropped
               AND pg_get_serial_sequence(%[1]s, a.attname) IS NOT NULL`, t)
	case model.SQLServer:
		sql = fmt.Sprintf("SELECT name, '' FROM sys.identity_columns WHERE object_id = OBJECT_ID(%s)", text(e, q))
	case model.Oracle:
		sql = fmt.Sprintf(`SELECT column_name, generation_type FROM all_tab_identity_cols
             WHERE owner = %s AND table_name = %s`, text(e, schema), text(e, table))
	default:
		return nil, nil
	}
	rows, err := catalogRows(ctx, s, sql)
	if err != nil {
		// all_tab_identity_cols only exists from 12c on.
		if e == model.Oracle && ctx.Err() == nil {
			return nil, nil
		}
		return nil, err
	}
	var out []identity
	for _, r := range rows {
		if len(r) < 2 || r[len(r)-2] == nil {
			continue
		}
		detail := ""
		if r[len(r)-1] != nil {
			detail = *r[len(r)-1]
		}
		out = append(out, identity{column: *r[len(r)-2], detail: detail})
	}
	return out, nil
}

// identityStatements returns the statements around inserting rows that
// carry identity values: before (SQL Server's IDENTITY_INSERT, an Oracle
// ALWAYS identity made BY DEFAULT) and after (back off, and the generator
// moved past the largest value).
func identityStatements(e model.Engine, table string, ids []identity, columns []string) (before, after []string) {
	var used []identity
	for _, i := range ids {
		if slices.Contains(columns, i.column) {
			used = append(used, i)
		}
	}
	if len(used) == 0 {
		return nil, nil
	}
	switch e {
	case model.SQLServer:
		return []string{"SET IDENTITY_INSERT " + table + " ON"}, []string{"SET IDENTITY_INSERT " + table + " OFF"}
	case model.Postgres:
		for _, i := range used {
			after = append(after, fmt.Sprintf("SELECT setval(%s, COALESCE(MAX(%s), 0) + 1, false) FROM %s",
				text(e, i.detail), ident(e, i.column), table))
		}
		return nil, after
	case model.Oracle:
		for _, i := range used {
			if i.detail == "ALWAYS" {
				before = append(before, fmt.Sprintf("ALTER TABLE %s MODIFY (%s GENERATED BY DEFAULT AS IDENTITY)",
					table, ident(e, i.column)))
			}
		}
		for _, i := range used {
			how := "BY DEFAULT"
			if i.detail == "ALWAYS" {
				how = "ALWAYS"
			}
			after = append(after, fmt.Sprintf("ALTER TABLE %s MODIFY (%s GENERATED %s AS IDENTITY (START WITH LIMIT VALUE))",
				table, ident(e, i.column), how))
		}
		return before, after
	}
	return nil, nil
}

// dependencyOrder orders tables so that a table comes after the tables its
// foreign keys point to (as far as cycles allow).
func dependencyOrder(ctx context.Context, s drivers.Session, schema string, tables []string) []string {
	e := s.Engine()
	var sql string
	switch e {
	case model.Postgres:
		sql = fmt.Sprintf(`SELECT cl.relname::text, rf.relname::text FROM pg_constraint c
             JOIN pg_class cl ON cl.oid = c.conrelid JOIN pg_namespace n ON n.oid = cl.relnamespace
             JOIN pg_class rf ON rf.oid = c.confrelid JOIN pg_namespace rn ON rn.oid = rf.relnamespace
             WHERE c.contype = 'f' AND n.nspname = %[1]s AND rn.nspname = %[1]s`, text(e, schema))
	case model.MySQL, model.MariaDB:
		sql = fmt.Sprintf(`SELECT TABLE_NAME, REFERENCED_TABLE_NAME FROM information_schema.REFERENTIAL_CONSTRAINTS
             WHERE CONSTRAINT_SCHEMA = %[1]s AND UNIQUE_CONSTRAINT_SCHEMA = %[1]s`, text(e, schema))
	case model.SQLServer:
		sql = fmt.Sprintf(`SELECT OBJECT_NAME(parent_object_id), OBJECT_NAME(referenced_object_id)
             FROM sys.foreign_keys
             WHERE OBJECT_SCHEMA_NAME(parent_object_id) = %[1]s
               AND OBJECT_SCHEMA_NAME(referenced_object_id) = %[1]s`, text(e, schema))
	case model.Oracle:
		sql = fmt.Sprintf(`SELECT c.table_name, r.table_name FROM all_constraints c
             JOIN all_constraints r ON r.owner = c.r_owner AND r.constraint_name = c.r_constraint_name
             WHERE c.constraint_type = 'R' AND c.owner = %[1]s AND r.owner = %[1]s`, text(e, schema))
	case model.SQLite:
		sql = fmt.Sprintf(`SELECT m.name, f."table" FROM %s.sqlite_schema m,
                    pragma_foreign_key_list(m.name, %s) f
             WHERE m.type = 'table'`, ident(e, schema), text(e, schema))
	default:
		// No foreign keys in Redis, CQL or ClickHouse.
		return tables
	}
	rows, err := catalogRows(ctx, s, sql)
	if err != nil {
		return tables
	}
	parents := map[string]map[string]bool{}
	for _, r := range rows {
		if len(r) < 2 || r[len(r)-1] == nil || r[len(r)-2] == nil {
			continue
		}
		child, parent := *r[len(r)-2], *r[len(r)-1]
		if parent != child {
			if parents[child] == nil {
				parents[child] = map[string]bool{}
			}
			parents[child][parent] = true
		}
	}
	return order(tables, parents)
}

// order is Kahn's order, keeping the given order among independent tables.
func order(tables []string, parents map[string]map[string]bool) []string {
	set := map[string]bool{}
	for _, t := range tables {
		set[t] = true
	}
	done := map[string]bool{}
	out := make([]string, 0, len(tables))
	left := slices.Clone(tables)
	for len(left) > 0 {
		before := len(left)
		kept := left[:0]
		for _, t := range left {
			ready := true
			for p := range parents[t] {
				if !done[p] && set[p] {
					ready = false
					break
				}
			}
			if ready {
				done[t] = true
				out = append(out, t)
			} else {
				kept = append(kept, t)
			}
		}
		left = kept
		if len(left) == before {
			// A cycle: keep the rest in their order.
			out = append(out, left...)
			left = nil
		}
	}
	return out
}
