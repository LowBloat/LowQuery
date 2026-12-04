package postgres

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// ObjectDDL returns the statements that create an object, read from the
// catalog: tables from pg_attribute, pg_constraint and pg_index, views,
// functions and sequences from pg_get_viewdef, pg_get_functiondef and
// pg_sequence.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	end, err := s.begin(ctx)
	if err != nil {
		return "", err
	}
	defer end()

	if kind == "function" || kind == "procedure" {
		rows, err := s.textRows(`SELECT pg_get_functiondef(p.oid)
                 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
                 WHERE n.nspname = $1
                   AND p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')' = $2`,
			schema, name)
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
		return strings.TrimRightFunc(def, unicode.IsSpace) + ";\n", nil
	}

	rel, err := s.textRows(`SELECT c.oid::text, c.relkind::text, c.relpersistence::text,
                    quote_ident(n.nspname) || '.' || quote_ident(c.relname)
             FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = $1 AND c.relname = $2`, schema, name)
	if err != nil {
		return "", err
	}
	if len(rel) == 0 {
		return "", apperr.NotFoundf("%s.%s was not found.", schema, name)
	}
	oid := cellText(rel[0], 0)
	relkind := cellText(rel[0], 1)
	target := cellText(rel[0], 3)
	var out string
	switch relkind {
	case "v", "m":
		def, err := s.textRows("SELECT pg_get_viewdef($1::text::oid, true)", oid)
		if err != nil {
			return "", err
		}
		body := ""
		if len(def) > 0 {
			body = cellText(def[0], 0)
		}
		body = strings.TrimRight(strings.TrimSpace(body), ";")
		if relkind == "v" {
			out = fmt.Sprintf("CREATE OR REPLACE VIEW %s AS\n%s;\n", target, body)
		} else {
			out = fmt.Sprintf("CREATE MATERIALIZED VIEW %s AS\n%s\nWITH DATA;\n", target, body)
		}
	case "S":
		if out, err = s.sequenceDDL(oid, target); err != nil {
			return "", err
		}
	case "r", "p", "f":
		if out, err = s.tableDDL(oid, relkind, cellText(rel[0], 2), target); err != nil {
			return "", err
		}
	default:
		return "", apperr.Invalidf("LowQuery cannot script this kind of relation (%s).", relkind)
	}

	// Indexes not behind a constraint, triggers and comments.
	extra, err := s.textRows(`SELECT * FROM (
               SELECT pg_get_indexdef(i.indexrelid) || ';' FROM pg_index i
               WHERE i.indrelid = $1::text::oid
                 AND NOT EXISTS (SELECT 1 FROM pg_constraint c
                                 WHERE c.conindid = i.indexrelid AND c.conrelid = i.indrelid)
               ORDER BY 1) ix
             UNION ALL
             SELECT * FROM (
               SELECT pg_get_triggerdef(t.oid, true) || ';' FROM pg_trigger t
               WHERE t.tgrelid = $1::text::oid AND NOT t.tgisinternal ORDER BY t.tgname) tr
             UNION ALL
             SELECT 'COMMENT ON ' || CASE c.relkind WHEN 'v' THEN 'VIEW'
                                      WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'S' THEN 'SEQUENCE'
                                      WHEN 'f' THEN 'FOREIGN TABLE' ELSE 'TABLE' END
                    || ' ' || $2::text || ' IS ' || quote_literal(d.description) || ';'
             FROM pg_description d JOIN pg_class c ON c.oid = d.objoid
             WHERE d.objoid = $1::text::oid AND d.classoid = 'pg_class'::regclass
               AND d.objsubid = 0
             UNION ALL
             SELECT * FROM (
               SELECT 'COMMENT ON COLUMN ' || $2::text || '.' || quote_ident(a.attname)
                      || ' IS ' || quote_literal(d.description) || ';'
               FROM pg_description d
               JOIN pg_attribute a ON a.attrelid = d.objoid AND a.attnum = d.objsubid
               WHERE d.objoid = $1::text::oid AND d.classoid = 'pg_class'::regclass
                 AND d.objsubid > 0
               ORDER BY d.objsubid) cm`, oid, target)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(out)
	for _, row := range extra {
		sb.WriteString("\n" + cellText(row, 0) + "\n")
	}
	return sb.String(), nil
}

func (s *Session) sequenceDDL(oid, target string) (string, error) {
	rows, err := s.textRows(`SELECT format_type(s.seqtypid, NULL), s.seqincrement::text, s.seqmin::text,
                s.seqmax::text, s.seqstart::text, s.seqcache::text, s.seqcycle::text
         FROM pg_sequence s WHERE s.seqrelid = $1::text::oid`, oid)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	q := rows[0]
	cycle := "NO "
	if cellText(q, 6) == "true" {
		cycle = ""
	}
	return fmt.Sprintf("CREATE SEQUENCE %s\n    AS %s\n    INCREMENT BY %s\n    MINVALUE %s\n    MAXVALUE %s\n    START WITH %s\n    CACHE %s\n    %sCYCLE;\n",
		target, cellText(q, 0), cellText(q, 1), cellText(q, 2), cellText(q, 3), cellText(q, 4),
		cellText(q, 5), cycle), nil
}

// tableDDL writes CREATE TABLE with columns, defaults, identity and
// generated columns, and the primary key, unique, check and exclusion
// constraints; foreign keys follow as ALTER TABLE so tables can be created
// in any order.
func (s *Session) tableDDL(oid, relkind, persistence, target string) (string, error) {
	// attidentity (10+) and attgenerated (12+) are read through to_jsonb so
	// older servers leave them empty instead of failing.
	columns, err := s.textRows(`SELECT quote_ident(a.attname), format_type(a.atttypid, a.atttypmod),
                a.attnotnull::text, pg_get_expr(d.adbin, d.adrelid),
                to_jsonb(a) ->> 'attidentity', to_jsonb(a) ->> 'attgenerated'
         FROM pg_attribute a
         LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
         WHERE a.attrelid = $1::text::oid AND a.attnum > 0 AND NOT a.attisdropped
         ORDER BY a.attnum`, oid)
	if err != nil {
		return "", err
	}
	constraints, err := s.textRows(`SELECT quote_ident(conname), pg_get_constraintdef(oid, true), contype::text
         FROM pg_constraint
         WHERE conrelid = $1::text::oid AND contype IN ('p', 'u', 'c', 'x', 'f') AND conislocal
         ORDER BY CASE contype WHEN 'p' THEN 0 WHEN 'u' THEN 1 WHEN 'c' THEN 2
                               WHEN 'x' THEN 3 ELSE 4 END, conname`, oid)
	if err != nil {
		return "", err
	}
	lines := make([]string, 0, len(columns)+len(constraints))
	for _, c := range columns {
		line := "    " + cellText(c, 0) + " " + cellText(c, 1)
		def := cellText(c, 3)
		identity, generated := cellText(c, 4), cellText(c, 5)
		switch {
		case identity == "a":
			line += " GENERATED ALWAYS AS IDENTITY"
		case identity == "d":
			line += " GENERATED BY DEFAULT AS IDENTITY"
		case generated == "s":
			line += " GENERATED ALWAYS AS (" + def + ") STORED"
		case generated == "v":
			line += " GENERATED ALWAYS AS (" + def + ") VIRTUAL"
		case def != "":
			line += " DEFAULT " + def
		}
		if cellText(c, 2) == "true" {
			line += " NOT NULL"
		}
		lines = append(lines, line)
	}
	var foreignKeys []string
	for _, c := range constraints {
		def := "CONSTRAINT " + cellText(c, 0) + " " + cellText(c, 1)
		if cellText(c, 2) == "f" {
			foreignKeys = append(foreignKeys, "ALTER TABLE "+target+" ADD "+def+";")
		} else {
			lines = append(lines, "    "+def)
		}
	}
	head := "CREATE TABLE"
	switch {
	case relkind == "f":
		head = "CREATE FOREIGN TABLE"
	case persistence == "u":
		head = "CREATE UNLOGGED TABLE"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s %s (\n%s\n)", head, target, strings.Join(lines, ",\n"))
	if relkind == "p" {
		key, err := s.textRows("SELECT pg_get_partkeydef($1::text::oid)", oid)
		if err != nil {
			return "", err
		}
		k := ""
		if len(key) > 0 {
			k = cellText(key[0], 0)
		}
		out.WriteString("\nPARTITION BY " + k)
	}
	if relkind == "f" {
		server, err := s.textRows(`SELECT quote_ident(s.srvname),
                    (SELECT string_agg(quote_ident(split_part(o, '=', 1)) || ' '
                            || quote_literal(substr(o, strpos(o, '=') + 1)), ', ')
                     FROM unnest(ft.ftoptions) o)
             FROM pg_foreign_table ft JOIN pg_foreign_server s ON s.oid = ft.ftserver
             WHERE ft.ftrelid = $1::text::oid`, oid)
		if err != nil {
			return "", err
		}
		if len(server) > 0 {
			out.WriteString("\nSERVER " + cellText(server[0], 0))
			if options := cellText(server[0], 1); options != "" {
				out.WriteString("\nOPTIONS (" + options + ")")
			}
		}
	}
	out.WriteString(";\n")
	for _, fk := range foreignKeys {
		out.WriteString("\n" + fk + "\n")
	}
	return out.String(), nil
}
