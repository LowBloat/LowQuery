package sqlserver

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// ObjectDDL returns the statements that create an object. Views, routines
// and triggers come from OBJECT_DEFINITION; tables, sequences, synonyms and
// alias types are scripted from the catalog. Batches are separated by GO.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	object := objectID(schema, name)
	target := quoteIdent(schema) + "." + quoteIdent(name)
	switch kind {
	case "view", "function", "procedure":
		rows, err := s.metadata(ctx, "SELECT OBJECT_DEFINITION("+object+")")
		if err != nil {
			return "", err
		}
		def := ""
		if len(rows) > 0 {
			def = cellText(rows[0], 0)
		}
		if strings.TrimSpace(def) == "" {
			return def, nil
		}
		return strings.TrimSpace(def) + "\nGO\n", nil
	case "table":
		return s.tableDDL(ctx, object, target)
	case "sequence":
		rows, err := s.metadata(ctx, `SELECT TYPE_NAME(s.user_type_id), CAST(s.start_value AS nvarchar(60)),
                                CAST(s.increment AS nvarchar(60)), CAST(s.minimum_value AS nvarchar(60)),
                                CAST(s.maximum_value AS nvarchar(60)), s.is_cycling, s.is_cached,
                                CAST(s.cache_size AS nvarchar(20))
                         FROM sys.sequences s WHERE s.object_id = `+object)
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return "", nil
		}
		q := rows[0]
		cache := "CACHE"
		switch size := cellText(q, 7); {
		case cellText(q, 6) == "false":
			cache = "NO CACHE"
		case size != "":
			cache = "CACHE " + size
		}
		cycle := "NO "
		if cellText(q, 5) == "true" {
			cycle = ""
		}
		return fmt.Sprintf("CREATE SEQUENCE %s\n    AS %s\n    START WITH %s\n    INCREMENT BY %s\n    MINVALUE %s\n    MAXVALUE %s\n    %sCYCLE\n    %s;\n",
			target, cellText(q, 0), cellText(q, 1), cellText(q, 2), cellText(q, 3), cellText(q, 4), cycle, cache), nil
	case "synonym":
		rows, err := s.metadata(ctx, "SELECT base_object_name FROM sys.synonyms WHERE object_id = "+object)
		if err != nil {
			return "", err
		}
		base := ""
		if len(rows) > 0 {
			base = cellText(rows[0], 0)
		}
		return "CREATE SYNONYM " + target + " FOR " + base + ";\n", nil
	case "type":
		rows, err := s.metadata(ctx, `SELECT b.name, CAST(t.max_length AS int), CAST(t.precision AS int),
                                CAST(t.scale AS int), t.is_nullable, t.is_table_type
                         FROM sys.types t
                         LEFT JOIN sys.types b ON b.user_type_id = t.system_type_id
                         WHERE t.schema_id = SCHEMA_ID(`+nstr(schema)+`) AND t.name = `+nstr(name))
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return "", nil
		}
		q := rows[0]
		if cellText(q, 5) == "true" {
			return "", apperr.Invalidf("LowQuery cannot script table types yet.")
		}
		num := func(i int) int64 {
			n, _ := strconv.ParseInt(cellText(q, i), 10, 64)
			return n
		}
		base := cellText(q, 0)
		ty := base
		switch base {
		case "varchar", "char", "varbinary", "binary":
			if num(1) == -1 {
				ty = base + "(max)"
			} else {
				ty = fmt.Sprintf("%s(%d)", base, num(1))
			}
		case "nvarchar", "nchar":
			if num(1) == -1 {
				ty = base + "(max)"
			} else {
				ty = fmt.Sprintf("%s(%d)", base, num(1)/2)
			}
		case "decimal", "numeric":
			ty = fmt.Sprintf("%s(%d,%d)", base, num(2), num(3))
		case "datetime2", "time", "datetimeoffset":
			ty = fmt.Sprintf("%s(%d)", base, num(3))
		}
		null := "NOT NULL"
		if cellText(q, 4) == "true" {
			null = "NULL"
		}
		return "CREATE TYPE " + target + " FROM " + ty + " " + null + ";\n", nil
	}
	return "", apperr.Invalidf("LowQuery cannot script a %s on SQL Server.", kind)
}

func (s *Session) tableDDL(ctx context.Context, object, target string) (string, error) {
	columns, err := s.metadata(ctx, `SELECT c.name, `+columnType+`, c.is_nullable, c.is_identity,
                        CAST(ic.seed_value AS nvarchar(60)), CAST(ic.increment_value AS nvarchar(60)),
                        cc.definition, cc.is_persisted, dc.name, dc.definition
                 FROM sys.columns c
                 JOIN sys.types t ON t.user_type_id = c.user_type_id
                 LEFT JOIN sys.identity_columns ic
                   ON ic.object_id = c.object_id AND ic.column_id = c.column_id
                 LEFT JOIN sys.computed_columns cc
                   ON cc.object_id = c.object_id AND cc.column_id = c.column_id
                 LEFT JOIN sys.default_constraints dc
                   ON dc.parent_object_id = c.object_id AND dc.parent_column_id = c.column_id
                 WHERE c.object_id = `+object+`
                 ORDER BY c.column_id`)
	if err != nil {
		return "", err
	}
	if len(columns) == 0 {
		return "", nil
	}
	lines := make([]string, 0, len(columns))
	for _, c := range columns {
		name := quoteIdent(cellText(c, 0))
		if computed := cellText(c, 6); computed != "" {
			persisted := ""
			if cellText(c, 7) == "true" {
				persisted = " PERSISTED"
			}
			lines = append(lines, "    "+name+" AS "+computed+persisted)
			continue
		}
		line := "    " + name + " " + cellText(c, 1)
		if cellText(c, 3) == "true" {
			line += fmt.Sprintf(" IDENTITY(%s,%s)", cellText(c, 4), cellText(c, 5))
		}
		if cellText(c, 2) == "true" {
			line += " NULL"
		} else {
			line += " NOT NULL"
		}
		if def := cellText(c, 9); def != "" {
			line += " CONSTRAINT " + quoteIdent(cellText(c, 8)) + " DEFAULT " + def
		}
		lines = append(lines, line)
	}

	// Primary key and unique constraints, one row per key column.
	keys, err := s.metadata(ctx, `SELECT kc.name, kc.type, i.type_desc, col.name, ic.is_descending_key
                 FROM sys.key_constraints kc
                 JOIN sys.indexes i ON i.object_id = kc.parent_object_id AND i.index_id = kc.unique_index_id
                 JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
                 JOIN sys.columns col ON col.object_id = ic.object_id AND col.column_id = ic.column_id
                 WHERE kc.parent_object_id = `+object+`
                 ORDER BY kc.type, kc.name, ic.key_ordinal`)
	if err != nil {
		return "", err
	}
	for _, g := range groupByFirst(keys) {
		kind := "UNIQUE"
		if cellText(g.rows[0], 1) == "PK" {
			kind = "PRIMARY KEY"
		}
		cols := make([]string, len(g.rows))
		for i, r := range g.rows {
			cols[i] = quoteIdent(cellText(r, 3)) + desc(cellText(r, 4))
		}
		lines = append(lines, fmt.Sprintf("    CONSTRAINT %s %s %s (%s)",
			quoteIdent(g.key), kind, cellText(g.rows[0], 2), strings.Join(cols, ", ")))
	}
	checks, err := s.metadata(ctx, `SELECT name, definition FROM sys.check_constraints
                 WHERE parent_object_id = `+object+` ORDER BY name`)
	if err != nil {
		return "", err
	}
	for _, c := range checks {
		lines = append(lines, "    CONSTRAINT "+quoteIdent(cellText(c, 0))+" CHECK "+cellText(c, 1))
	}
	var out strings.Builder
	out.WriteString("CREATE TABLE " + target + " (\n" + strings.Join(lines, ",\n") + "\n);\n")

	indexes, err := s.metadata(ctx, `SELECT i.name, i.is_unique, i.type_desc, c.name, ic.is_descending_key,
                        ic.is_included_column, i.filter_definition
                 FROM sys.indexes i
                 JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
                 JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
                 WHERE i.object_id = `+object+` AND i.is_primary_key = 0
                   AND i.is_unique_constraint = 0 AND i.type IN (1, 2)
                 ORDER BY i.name, ic.is_included_column, ic.key_ordinal, ic.index_column_id`)
	if err != nil {
		return "", err
	}
	for _, g := range groupByFirst(indexes) {
		unique := ""
		if cellText(g.rows[0], 1) == "true" {
			unique = "UNIQUE "
		}
		var key, include []string
		for _, r := range g.rows {
			if cellText(r, 5) == "true" {
				include = append(include, quoteIdent(cellText(r, 3)))
			} else {
				key = append(key, quoteIdent(cellText(r, 3))+desc(cellText(r, 4)))
			}
		}
		fmt.Fprintf(&out, "\nCREATE %s%s INDEX %s ON %s (%s)",
			unique, cellText(g.rows[0], 2), quoteIdent(g.key), target, strings.Join(key, ", "))
		if len(include) > 0 {
			out.WriteString(" INCLUDE (" + strings.Join(include, ", ") + ")")
		}
		if filter := cellText(g.rows[0], 6); filter != "" {
			out.WriteString(" WHERE " + filter)
		}
		out.WriteString(";\n")
	}

	foreignKeys, err := s.metadata(ctx, `SELECT fk.name, SCHEMA_NAME(rt.schema_id), rt.name, pc.name, rc.name,
                        fk.delete_referential_action_desc, fk.update_referential_action_desc
                 FROM sys.foreign_keys fk
                 JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id
                 JOIN sys.objects rt ON rt.object_id = fk.referenced_object_id
                 JOIN sys.columns pc ON pc.object_id = fkc.parent_object_id
                  AND pc.column_id = fkc.parent_column_id
                 JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id
                  AND rc.column_id = fkc.referenced_column_id
                 WHERE fk.parent_object_id = `+object+`
                 ORDER BY fk.name, fkc.constraint_column_id`)
	if err != nil {
		return "", err
	}
	for _, g := range groupByFirst(foreignKeys) {
		cols := func(i int) string {
			names := make([]string, len(g.rows))
			for j, r := range g.rows {
				names[j] = quoteIdent(cellText(r, i))
			}
			return strings.Join(names, ", ")
		}
		first := g.rows[0]
		fmt.Fprintf(&out, "\nALTER TABLE %s ADD CONSTRAINT %s FOREIGN KEY (%s) REFERENCES %s.%s (%s)",
			target, quoteIdent(g.key), cols(3), quoteIdent(cellText(first, 1)), quoteIdent(cellText(first, 2)), cols(4))
		for _, ev := range []struct{ event, action string }{
			{"DELETE", cellText(first, 5)},
			{"UPDATE", cellText(first, 6)},
		} {
			if ev.action != "NO_ACTION" && ev.action != "" {
				out.WriteString(" ON " + ev.event + " " + strings.ReplaceAll(ev.action, "_", " "))
			}
		}
		out.WriteString(";\n")
	}

	triggers, err := s.metadata(ctx, `SELECT OBJECT_DEFINITION(object_id) FROM sys.triggers
                 WHERE parent_id = `+object+` ORDER BY name`)
	if err != nil {
		return "", err
	}
	var bodies []string
	for _, r := range triggers {
		if def := cellText(r, 0); strings.TrimSpace(def) != "" {
			bodies = append(bodies, def)
		}
	}
	if len(bodies) > 0 {
		out.WriteString("GO\n")
		for _, t := range bodies {
			out.WriteString("\n" + strings.TrimSpace(t) + "\nGO\n")
		}
	}
	return out.String(), nil
}

type rowGroup struct {
	key  string
	rows [][]*string
}

// groupByFirst groups consecutive rows sharing their first column (catalog
// rows ordered by name).
func groupByFirst(rows [][]*string) []rowGroup {
	var groups []rowGroup
	for _, r := range rows {
		key := cellText(r, 0)
		if n := len(groups); n > 0 && groups[n-1].key == key {
			groups[n-1].rows = append(groups[n-1].rows, r)
		} else {
			groups = append(groups, rowGroup{key: key, rows: [][]*string{r}})
		}
	}
	return groups
}

func desc(isDescending string) string {
	if isDescending == "true" {
		return " DESC"
	}
	return ""
}
