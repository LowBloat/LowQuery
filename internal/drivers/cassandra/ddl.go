package cassandra

import (
	"context"
	"sort"
	"strings"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// ObjectDDL builds the CREATE statements from system_schema: DESCRIBE is a
// cqlsh command, not part of the protocol.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	switch kind {
	case "keyspace", "table", "matview", "type", "function", "aggregate", "index":
	default:
		return "", apperr.Invalidf("LowQuery cannot script a %s on Cassandra.", kind)
	}
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	switch kind {
	case "keyspace":
		return s.keyspaceDDL(opCtx, name)
	case "table":
		return s.tableDDL(opCtx, schema, name)
	case "matview":
		return s.viewDDL(opCtx, schema, name)
	case "type":
		return s.typeDDL(opCtx, schema, name)
	case "function":
		return s.functionDDL(opCtx, schema, name)
	case "aggregate":
		return s.aggregateDDL(opCtx, schema, name)
	default:
		return s.indexDDL(opCtx, schema, name)
	}
}

func (s *Session) keyspaceDDL(ctx context.Context, name string) (string, error) {
	f, err := s.fetch(ctx, "SELECT * FROM system_schema.keyspaces WHERE keyspace_name = "+lit(name))
	if err != nil || len(f.rows) == 0 {
		return "", err
	}
	row := f.rows[0]
	replication, ok := f.literalOf(row, "replication")
	if !ok {
		replication = "{}"
	}
	durable, ok := f.literalOf(row, "durable_writes")
	if !ok {
		durable = "true"
	}
	return "CREATE KEYSPACE " + quoteName(name) + " WITH replication = " + replication +
		"\n    AND durable_writes = " + durable + ";\n", nil
}

func (s *Session) typeDDL(ctx context.Context, keyspace, name string) (string, error) {
	f, err := s.fetch(ctx, "SELECT * FROM system_schema.types WHERE keyspace_name = "+lit(keyspace)+
		" AND type_name = "+lit(name))
	if err != nil || len(f.rows) == 0 {
		return "", err
	}
	row := f.rows[0]
	names := f.textList(row, "field_names")
	types := f.textList(row, "field_types")
	var fields []string
	for i := 0; i < len(names) && i < len(types); i++ {
		fields = append(fields, "    "+quoteName(names[i])+" "+types[i])
	}
	return "CREATE TYPE " + quoteName(keyspace) + "." + quoteName(name) + " (\n" +
		strings.Join(fields, ",\n") + "\n);\n", nil
}

func (s *Session) tableDDL(ctx context.Context, keyspace, name string) (string, error) {
	f, err := s.fetch(ctx, "SELECT * FROM system_schema.tables WHERE keyspace_name = "+lit(keyspace)+
		" AND table_name = "+lit(name))
	if err != nil || len(f.rows) == 0 {
		return "", err
	}
	columns, err := s.catalogColumns(ctx, keyspace, name)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	writeCreate(&out, "CREATE TABLE "+quoteName(keyspace)+"."+quoteName(name), columns,
		tableOptions(f, f.rows[0], s.legacy()))
	out.WriteByte('\n')
	indexes, err := s.indexStatements(ctx, keyspace, &name, nil)
	if err != nil {
		return "", err
	}
	for _, statement := range indexes {
		out.WriteString(statement)
		out.WriteByte('\n')
	}
	return out.String(), nil
}

func (s *Session) viewDDL(ctx context.Context, keyspace, name string) (string, error) {
	f, err := s.fetch(ctx, "SELECT * FROM system_schema.views WHERE keyspace_name = "+lit(keyspace)+
		" AND view_name = "+lit(name))
	if err != nil || len(f.rows) == 0 {
		return "", err
	}
	row := f.rows[0]
	columns, err := s.catalogColumns(ctx, keyspace, name)
	if err != nil {
		return "", err
	}
	base, _ := f.text(row, "base_table_name")
	selected := "*"
	if !f.boolean(row, "include_all_columns") {
		names := make([]string, len(columns))
		for i, c := range columns {
			names[i] = quoteName(c.name)
		}
		selected = strings.Join(names, ", ")
	}
	where, _ := f.text(row, "where_clause")
	header := "CREATE MATERIALIZED VIEW " + quoteName(keyspace) + "." + quoteName(name) + " AS\n    SELECT " +
		selected + "\n    FROM " + quoteName(keyspace) + "." + quoteName(base) + "\n    WHERE " + where
	var out strings.Builder
	writePrimaryKey(&out, header, columns, tableOptions(f, row, s.legacy()))
	return out.String(), nil
}

type catalogColumn struct {
	name     string
	typeName string
	// partition_key, clustering, static or regular.
	kind       string
	position   int32
	descending bool
}

func (c catalogColumn) rank() int {
	switch c.kind {
	case "partition_key":
		return 0
	case "clustering":
		return 1
	case "static":
		return 2
	}
	return 3
}

func (s *Session) catalogColumns(ctx context.Context, keyspace, table string) ([]catalogColumn, error) {
	f, err := s.fetch(ctx, "SELECT column_name, type, kind, position, clustering_order "+
		"FROM system_schema.columns WHERE keyspace_name = "+lit(keyspace)+" AND table_name = "+lit(table))
	if err != nil {
		return nil, err
	}
	var cols []catalogColumn
	for _, r := range f.rows {
		name, ok := f.text(r, "column_name")
		if !ok {
			continue
		}
		typ, ok := f.text(r, "type")
		if !ok {
			continue
		}
		kind, _ := f.text(r, "kind")
		order, _ := f.text(r, "clustering_order")
		cols = append(cols, catalogColumn{
			name:       name,
			typeName:   typ,
			kind:       asciiLower(kind),
			position:   f.integer(r, "position"),
			descending: strings.EqualFold(order, "desc"),
		})
	}
	sortCatalogColumns(cols)
	return cols, nil
}

func sortCatalogColumns(cols []catalogColumn) {
	sort.Slice(cols, func(i, j int) bool {
		a, b := cols[i], cols[j]
		if a.rank() != b.rank() {
			return a.rank() < b.rank()
		}
		if a.position != b.position {
			return a.position < b.position
		}
		return a.name < b.name
	})
}

// indexStatements returns the CREATE INDEX statements of a table, or of the
// one index named only.
func (s *Session) indexStatements(ctx context.Context, keyspace string, table, only *string) ([]string, error) {
	f, err := s.fetch(ctx, "SELECT * FROM system_schema.indexes WHERE keyspace_name = "+lit(keyspace))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, row := range f.rows {
		index, ok1 := f.text(row, "index_name")
		on, ok2 := f.text(row, "table_name")
		if !ok1 || !ok2 {
			continue
		}
		if (table != nil && *table != on) || (only != nil && *only != index) {
			continue
		}
		kind, _ := f.text(row, "kind")
		var options [][2]string
		target, class, hasClass := "", "", false
		for _, kv := range f.textMap(row, "options") {
			switch kv[0] {
			case "target":
				if target == "" {
					target = kv[1]
					continue
				}
			case "class_name":
				if !hasClass {
					class, hasClass = kv[1], true
					continue
				}
			}
			options = append(options, kv)
		}
		custom := ""
		if kind == "CUSTOM" {
			custom = "CUSTOM "
		}
		statement := "CREATE " + custom + "INDEX " + quoteName(index) + " ON " + quoteName(keyspace) + "." +
			quoteName(on) + " (" + target + ")"
		if hasClass {
			statement += " USING " + quoteStr(class)
			if len(options) > 0 {
				sort.Slice(options, func(i, j int) bool {
					if options[i][0] != options[j][0] {
						return options[i][0] < options[j][0]
					}
					return options[i][1] < options[j][1]
				})
				pairs := make([]string, len(options))
				for i, kv := range options {
					pairs[i] = quoteStr(kv[0]) + ": " + quoteStr(kv[1])
				}
				statement += " WITH OPTIONS = {" + strings.Join(pairs, ", ") + "}"
			}
		}
		out = append(out, statement+";")
	}
	return out, nil
}

func (s *Session) indexDDL(ctx context.Context, keyspace, name string) (string, error) {
	statements, err := s.indexStatements(ctx, keyspace, nil, &name)
	if err != nil {
		return "", err
	}
	return strings.Join(statements, "\n"), nil
}

// routineRow finds a function or aggregate, named name(argument types) in
// the tree.
func (s *Session) routineRow(ctx context.Context, table, column, keyspace, name string) (*fetched, [][]byte, error) {
	bare, args, found := strings.Cut(name, "(")
	if found {
		args = strings.TrimRight(args, ")")
	}
	f, err := s.fetch(ctx, "SELECT * FROM system_schema."+table+" WHERE keyspace_name = "+lit(keyspace)+
		" AND "+column+" = "+lit(bare))
	if err != nil {
		return nil, nil, err
	}
	for _, r := range f.rows {
		if strings.Join(f.textList(r, "argument_types"), ", ") == strings.TrimSpace(args) {
			return f, r, nil
		}
	}
	return nil, nil, nil
}

func (s *Session) functionDDL(ctx context.Context, keyspace, name string) (string, error) {
	f, row, err := s.routineRow(ctx, "functions", "function_name", keyspace, name)
	if err != nil || row == nil {
		return "", err
	}
	names := f.textList(row, "argument_names")
	types := f.textList(row, "argument_types")
	var args []string
	for i := 0; i < len(names) && i < len(types); i++ {
		args = append(args, quoteName(names[i])+" "+types[i])
	}
	onNull := "RETURNS NULL ON NULL INPUT"
	if f.boolean(row, "called_on_null_input") {
		onNull = "CALLED ON NULL INPUT"
	}
	body, _ := f.text(row, "body")
	fn, ok := f.text(row, "function_name")
	if !ok {
		fn = name
	}
	returns, _ := f.text(row, "return_type")
	language, _ := f.text(row, "language")
	return "CREATE OR REPLACE FUNCTION " + quoteName(keyspace) + "." + quoteName(fn) + " (" +
		strings.Join(args, ", ") + ")\n    " + onNull + "\n    RETURNS " + returns + "\n    LANGUAGE " +
		language + "\n    AS " + dollarBody(body) + ";\n", nil
}

func (s *Session) aggregateDDL(ctx context.Context, keyspace, name string) (string, error) {
	f, row, err := s.routineRow(ctx, "aggregates", "aggregate_name", keyspace, name)
	if err != nil || row == nil {
		return "", err
	}
	agg, ok := f.text(row, "aggregate_name")
	if !ok {
		agg = name
	}
	stateFunc, _ := f.text(row, "state_func")
	stateType, _ := f.text(row, "state_type")
	out := "CREATE OR REPLACE AGGREGATE " + quoteName(keyspace) + "." + quoteName(agg) + " (" +
		strings.Join(f.textList(row, "argument_types"), ", ") + ")\n    SFUNC " + quoteName(stateFunc) +
		"\n    STYPE " + stateType
	if fin, ok := f.text(row, "final_func"); ok {
		out += "\n    FINALFUNC " + quoteName(fin)
	}
	if init, ok := f.text(row, "initcond"); ok {
		out += "\n    INITCOND " + init
	}
	return out + ";\n", nil
}

// tableOptions are the options a CREATE TABLE / CREATE MATERIALIZED VIEW
// can carry, in the order cqlsh writes them, taken from the catalog row.
func tableOptions(f *fetched, row [][]byte, legacy bool) []string {
	names := []string{
		"additional_write_policy",
		"allow_auto_snapshot",
		"bloom_filter_fp_chance",
		"caching",
		"comment",
		"compaction",
		"compression",
		"crc_check_chance",
		"default_time_to_live",
		"gc_grace_seconds",
		"incremental_backups",
		"max_index_interval",
		"memtable",
		"memtable_flush_period_in_ms",
		"min_index_interval",
		"read_repair",
		"speculative_retry",
	}
	// Cassandra 3.x still has the read repair chances that 4.0 removed (it
	// refuses them as options).
	if legacy {
		names = append(names, "dclocal_read_repair_chance", "read_repair_chance")
	}
	var out []string
	for _, name := range names {
		if v, ok := f.literalOf(row, name); ok {
			out = append(out, name+" = "+v)
		}
	}
	return out
}

func writeCreate(out *strings.Builder, header string, columns []catalogColumn, options []string) {
	out.WriteString(header + " (\n")
	for _, c := range columns {
		static := ""
		if c.kind == "static" {
			static = " static"
		}
		out.WriteString("    " + quoteName(c.name) + " " + c.typeName + static + ",\n")
	}
	out.WriteString("    PRIMARY KEY (" + primaryKey(columns) + ")\n)")
	writeWith(out, columns, options)
}

// writePrimaryKey writes a materialized view, whose key follows the select
// rather than a column list.
func writePrimaryKey(out *strings.Builder, header string, columns []catalogColumn, options []string) {
	out.WriteString(header + "\n    PRIMARY KEY (" + primaryKey(columns) + ")")
	writeWith(out, columns, options)
}

func writeWith(out *strings.Builder, columns []catalogColumn, options []string) {
	var clustering []string
	for _, c := range columns {
		if c.kind == "clustering" {
			order := "ASC"
			if c.descending {
				order = "DESC"
			}
			clustering = append(clustering, quoteName(c.name)+" "+order)
		}
	}
	var parts []string
	if len(clustering) > 0 {
		parts = append(parts, "CLUSTERING ORDER BY ("+strings.Join(clustering, ", ")+")")
	}
	parts = append(parts, options...)
	for i, part := range parts {
		if i == 0 {
			out.WriteString("\n    WITH " + part)
		} else {
			out.WriteString("\n    AND " + part)
		}
	}
	out.WriteString(";\n")
}

// primaryKey is "(a, b), c, d" for a table keyed by (a, b) with clustering
// columns c, d.
func primaryKey(columns []catalogColumn) string {
	var partition, clustering []string
	for _, c := range columns {
		switch c.kind {
		case "partition_key":
			partition = append(partition, quoteName(c.name))
		case "clustering":
			clustering = append(clustering, quoteName(c.name))
		}
	}
	head := "(" + strings.Join(partition, ", ") + ")"
	if len(partition) == 1 {
		head = partition[0]
	}
	return strings.Join(append([]string{head}, clustering...), ", ")
}

// dollarBody writes a function body as $$...$$, or as a quoted string when
// it holds $$.
func dollarBody(body string) string {
	if strings.Contains(body, "$$") {
		return quoteStr(body)
	}
	return "$$" + body + "$$"
}
