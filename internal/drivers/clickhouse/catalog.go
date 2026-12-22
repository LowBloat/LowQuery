package clickhouse

import (
	"context"
	"slices"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// SystemDatabases belong to the server; they are listed after the user's.
var SystemDatabases = []string{"system", "information_schema", "INFORMATION_SCHEMA"}

func cell(row model.Row, i int) string {
	if i >= len(row) || row[i] == nil {
		return ""
	}
	return *row[i]
}

func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	rows, err := s.catalog(ctx, "SELECT name FROM system.databases ORDER BY name")
	if err != nil {
		return nil, err
	}
	names := []string{}
	var system []string
	for _, r := range rows {
		if n := cell(r, 0); slices.Contains(SystemDatabases, n) {
			system = append(system, n)
		} else {
			names = append(names, n)
		}
	}
	return append(names, system...), nil
}

// ListObjects lists tables, views, materialized views and dictionaries. The
// tables a materialized view keeps its rows in (.inner...) are left out: they
// come and go with it.
func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	rows, err := s.catalog(ctx, "SELECT name, engine FROM system.tables WHERE database = "+QuoteText(schema)+
		" AND NOT startsWith(name, '.inner') ORDER BY name")
	if err != nil {
		return nil, err
	}
	out := []model.DbObject{}
	for _, kind := range []string{"table", "view", "matview", "dictionary"} {
		for _, r := range rows {
			if objectKind(cell(r, 1)) == kind {
				out = append(out, model.DbObject{Name: cell(r, 0), Kind: kind})
			}
		}
	}
	return out, nil
}

func objectKind(engine string) string {
	switch engine {
	case "View", "SystemView", "LiveView", "WindowView":
		return "view"
	case "MaterializedView":
		return "matview"
	case "Dictionary":
		return "dictionary"
	}
	return "table"
}

func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	rows, err := s.catalog(ctx, "SELECT name, type, default_kind, default_expression, is_in_primary_key FROM system.columns"+
		" WHERE database = "+QuoteText(schema)+" AND table = "+QuoteText(table)+" ORDER BY position")
	if err != nil {
		return nil, err
	}
	out := make([]model.DbColumn, 0, len(rows))
	for _, r := range rows {
		c := model.DbColumn{
			Name:       cell(r, 0),
			TypeName:   cell(r, 1),
			Nullable:   nullable(cell(r, 1)),
			PrimaryKey: cell(r, 4) == "1",
		}
		// MATERIALIZED, ALIAS and EPHEMERAL columns keep the word: an INSERT
		// cannot give them a value.
		switch cell(r, 2) {
		case "":
		case "DEFAULT":
			c.DefaultValue = model.Str(cell(r, 3))
		default:
			c.DefaultValue = model.Str(strings.TrimSpace(cell(r, 2) + " " + cell(r, 3)))
		}
		out = append(out, c)
	}
	return out, nil
}

// ObjectDDL is the server's own SHOW CREATE.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	target := QuoteName(schema) + "." + QuoteName(name)
	switch kind {
	case "database":
		target = "DATABASE " + QuoteName(name)
	case "table", "view", "matview":
		target = "TABLE " + target
	case "dictionary":
		target = "DICTIONARY " + target
	default:
		return "", apperr.Invalidf("LowQuery cannot script a %s on ClickHouse.", kind)
	}
	rows, err := s.catalog(ctx, "SHOW CREATE "+target)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", apperr.NotFoundf("%s was not found.", name)
	}
	return cell(rows[0], 0) + ";\n", nil
}
