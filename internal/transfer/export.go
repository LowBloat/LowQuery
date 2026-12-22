package transfer

// Exports a table, a view or a whole schema: a SQL script (structure, data
// or both) that runs back on the same database, or the rows as CSV or JSON.
// Rows are streamed from the server to the file, never held in memory.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/clickhouse"
	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/model"
)

type ExportFormat string

const (
	FormatSQL ExportFormat = "sql"
	FormatCSV ExportFormat = "csv"
	// CSV that Excel opens with accents and columns right: `;`, BOM, CRLF.
	FormatCSVExcel ExportFormat = "csv-excel"
	FormatJSON     ExportFormat = "json"
)

func (f *ExportFormat) UnmarshalJSON(b []byte) error {
	return unmarshalVariant(b, (*string)(f), "sql", "csv", "csv-excel", "json")
}

type ExportContent string

const (
	ContentAll       ExportContent = "all"
	ContentStructure ExportContent = "structure"
	ContentData      ExportContent = "data"
)

func (c *ExportContent) UnmarshalJSON(b []byte) error {
	return unmarshalVariant(b, (*string)(c), "all", "structure", "data")
}

// unmarshalVariant reads a string that must be one of variants.
func unmarshalVariant(b []byte, out *string, variants ...string) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if !slices.Contains(variants, s) {
		return fmt.Errorf("unknown variant `%s`, expected one of `%s`", s, strings.Join(variants, "`, `"))
	}
	*out = s
	return nil
}

type ExportRequest struct {
	JobID     string `json:"jobId"`
	SessionID string `json:"sessionId"`
	Schema    string `json:"schema"`
	// The objects to export; nil (JSON null) exports the whole schema.
	Objects *[]model.DbObject `json:"objects"`
	Format  ExportFormat      `json:"format"`
	Content ExportContent     `json:"content"`
	// A file, or a folder for CSV/JSON of several tables.
	Path string `json:"path"`
	// Header comment: the app version and the source.
	Source string `json:"source"`
}

type ExportSummary struct {
	Objects int      `json:"objects"`
	Rows    uint64   `json:"rows"`
	Files   []string `json:"files"`
	// Objects that could not be scripted, with the reason.
	Warnings []string `json:"warnings"`
}

// structureOrder holds the kinds a schema export scripts, in the order they
// are created. Cassandra indexes are not listed: the DDL of their table
// already ends with them.
var structureOrder = []string{
	"sequence", "type", "table", "dictionary", "foreign", "view", "matview", "function",
	"aggregate", "procedure", "package", "synonym",
}

var dataKinds = []string{"table", "view", "matview", "foreign", "dictionary"}

// Export writes the rows or the script of req to req.Path. ctx cancels it
// (see Jobs); report receives progress (may be nil). A cancelled or failed
// export leaves no file behind.
func Export(ctx context.Context, s drivers.Session, req ExportRequest, report func(Progress)) (*ExportSummary, error) {
	switch req.Format {
	case FormatSQL, FormatCSV, FormatCSVExcel, FormatJSON:
	default:
		return nil, apperr.Invalidf("Unknown export format %q.", req.Format)
	}
	whole := req.Objects == nil
	e := s.Engine()
	var objects []model.DbObject
	if whole {
		list, err := s.ListObjects(ctx, req.Schema)
		if err != nil {
			return nil, err
		}
		objects = list
	} else {
		objects = slices.Clone(*req.Objects)
	}
	if ms, ok := s.(*mongodb.Session); ok {
		return exportMongo(ctx, ms, req, objects, reporter(req.JobID, report))
	}
	objects = slices.DeleteFunc(objects, func(o model.DbObject) bool {
		return !slices.Contains(structureOrder, o.Kind)
	})
	var own map[string]bool
	if whole && e == model.ClickHouse && !(req.Format == FormatSQL && req.Content == ContentStructure) {
		var err error
		if own, err = ownRows(ctx, s, req.Schema); err != nil {
			return nil, err
		}
	}
	// A schema export dumps the rows of tables; picking a view exports its rows.
	var data, elsewhere []string
	for _, o := range objects {
		var keep bool
		switch {
		case whole:
			keep = o.Kind == "table"
			if keep && own != nil && !own[o.Name] {
				keep = false
				elsewhere = append(elsewhere, fmt.Sprintf(
					"table %s: its rows were not exported, because its engine reads them from somewhere else. Export the table on its own to get them.", o.Name))
			}
		case (e == model.Cassandra || e == model.ClickHouse) && req.Format == FormatSQL:
			// Views and dictionaries cannot be INSERTed into.
			keep = o.Kind == "table"
		default:
			keep = slices.Contains(dataKinds, o.Kind)
		}
		if keep {
			data = append(data, o.Name)
		}
	}
	data = dependencyOrder(ctx, s, req.Schema, data)
	progress := reporter(req.JobID, report)
	write := func() (*ExportSummary, error) { return exportRows(ctx, s, req, data, progress) }
	if req.Format == FormatSQL {
		write = func() (*ExportSummary, error) { return exportSQL(ctx, s, req, objects, data, progress) }
	}
	summary, err := write()
	if err != nil {
		return nil, err
	}
	summary.Warnings = append(summary.Warnings, elsewhere...)
	return summary, nil
}

type progressFunc = func(object string, step, steps int, rows uint64)

// output writes to `<path>.part` and renames it at the end, so a cancelled
// or failed export leaves no half file behind. Write errors are kept and
// reported by check and finish.
type output struct {
	path string
	part string
	file *os.File
	w    *bufio.Writer
	err  error
}

func createOutput(path string) (*output, error) {
	part := path + ".part"
	f, err := os.Create(part)
	if err != nil {
		return nil, ioError(err)
	}
	return &output{path: path, part: part, file: f, w: bufio.NewWriterSize(f, 1<<20)}, nil
}

func (o *output) Write(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	n, err := o.w.Write(p)
	if err != nil {
		o.err = err
	}
	return n, err
}

func (o *output) print(s string) { _, _ = o.Write([]byte(s)) }

// check returns the first write error.
func (o *output) check() error { return ioError(o.err) }

func (o *output) finish() (string, error) {
	if o.err == nil {
		o.err = o.w.Flush()
	}
	closeErr := o.file.Close()
	if o.err == nil {
		o.err = closeErr
	}
	if o.err != nil {
		_ = os.Remove(o.part)
		return "", ioError(o.err)
	}
	if err := os.Rename(o.part, o.path); err != nil {
		_ = os.Remove(o.part)
		return "", ioError(err)
	}
	return o.path, nil
}

func (o *output) abandon() {
	_ = o.file.Close()
	_ = os.Remove(o.part)
}

func comment(text string) string {
	var b strings.Builder
	for _, l := range rustLines(text) {
		b.WriteString("-- ")
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// needsTerminator reports whether a statement needs its ending in a script,
// after DDL that may end in `/` or `GO`.
func needsTerminator(ddl string) bool {
	lines := rustLines(strings.TrimRightFunc(ddl, unicode.IsSpace))
	last := ""
	if len(lines) > 0 {
		last = strings.TrimSpace(lines[len(lines)-1])
	}
	return !(strings.HasSuffix(last, ";") || last == "/" || strings.EqualFold(last, "GO") ||
		strings.EqualFold(last, "DELIMITER ;"))
}

func exportSQL(ctx context.Context, s drivers.Session, req ExportRequest, objects []model.DbObject, data []string, progress progressFunc) (*ExportSummary, error) {
	out, err := createOutput(req.Path)
	if err != nil {
		return nil, err
	}
	summary, err := writeScript(ctx, s, req, objects, data, progress, out)
	if err == nil {
		err = out.check()
	}
	if err != nil {
		out.abandon()
		return nil, err
	}
	file, err := out.finish()
	if err != nil {
		return nil, err
	}
	summary.Files = append(summary.Files, file)
	return summary, nil
}

func writeScript(ctx context.Context, s drivers.Session, req ExportRequest, objects []model.DbObject, data []string, progress progressFunc, w *output) (*ExportSummary, error) {
	e := s.Engine()
	summary := newExportSummary()
	w.print(comment(req.Source))
	w.print("\n")
	mysql := isMySQL(e)
	if mysql {
		w.print("SET FOREIGN_KEY_CHECKS = 0;\n\n")
	}
	structure := req.Content != ContentData
	withRows := req.Content != ContentStructure
	// Foreign keys PostgreSQL and SQL Server script as ALTER TABLE go to the
	// end, after every table and its rows exist.
	var foreignKeys []string
	// ClickHouse materialized views that write to another table come after the
	// rows too: that table's rows are in the script, and the view would write
	// them a second time while the script fills its source.
	var afterRows []string
	total := 0
	if structure {
		total += len(objects)
	}
	if withRows {
		total += len(data)
	}
	step := 0

	if structure {
		var ordered []model.DbObject
		for _, kind := range structureOrder {
			if kind == "table" {
				var tables []string
				for _, o := range objects {
					if o.Kind == "table" {
						tables = append(tables, o.Name)
					}
				}
				for _, name := range dependencyOrder(ctx, s, req.Schema, tables) {
					for _, o := range objects {
						if o.Kind == "table" && o.Name == name {
							ordered = append(ordered, o)
						}
					}
				}
			} else {
				for _, o := range objects {
					if o.Kind == kind {
						ordered = append(ordered, o)
					}
				}
			}
		}
		for _, o := range ordered {
			if ctx.Err() != nil {
				return nil, apperr.CancelledErr()
			}
			step++
			progress(o.Name, step, total, 0)
			ddl, err := s.ObjectDDL(ctx, req.Schema, o.Name, o.Kind)
			if err != nil {
				if ctx.Err() != nil {
					return nil, apperr.CancelledErr()
				}
				msg := apperr.From(err).Message
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("%s %s: %s", o.Kind, o.Name, msg))
				w.print(comment(fmt.Sprintf("%s %s was not scripted: %s", o.Kind, o.Name, msg)))
				w.print("\n")
			} else {
				var body strings.Builder
				for _, line := range rustLines(ddl) {
					t := strings.TrimLeftFunc(line, unicode.IsSpace)
					if strings.HasPrefix(t, "ALTER TABLE") && strings.Contains(t, " FOREIGN KEY ") {
						foreignKeys = append(foreignKeys, line)
					} else {
						body.WriteString(line)
						body.WriteByte('\n')
					}
				}
				b := strings.TrimRightFunc(body.String(), unicode.IsSpace)
				if needsTerminator(b) {
					b += ";"
				}
				b = comment(o.Kind+" "+o.Name) + b + "\n\n"
				if withRows && e == model.ClickHouse && o.Kind == "matview" && clickhouse.WritesToTable(ddl) {
					afterRows = append(afterRows, b)
				} else {
					w.print(b)
				}
			}
			summary.Objects++
			if err := w.check(); err != nil {
				return nil, err
			}
		}
	}

	if withRows {
		for _, table := range data {
			if ctx.Err() != nil {
				return nil, apperr.CancelledErr()
			}
			step++
			current := step
			rows, err := writeTableRows(ctx, s, req.Schema, table, w, func(n uint64) {
				progress(table, current, total, n)
			})
			if err != nil {
				return nil, err
			}
			summary.Rows += rows
			if !structure {
				summary.Objects++
			}
		}
	}

	for _, view := range afterRows {
		w.print(view)
	}
	if len(foreignKeys) > 0 {
		w.print(comment("Foreign keys"))
		for _, fk := range foreignKeys {
			w.print(strings.TrimSpace(fk) + "\n")
		}
		w.print("\n")
	}
	if mysql {
		w.print("SET FOREIGN_KEY_CHECKS = 1;\n")
	}
	return summary, nil
}

func newExportSummary() *ExportSummary {
	return &ExportSummary{Files: []string{}, Warnings: []string{}}
}

// writeTableRows writes INSERT statements for every row of a table, with
// what identity columns need around them.
func writeTableRows(ctx context.Context, s drivers.Session, schema, table string, w *output, progress func(uint64)) (uint64, error) {
	e := s.Engine()
	generated, err := generatedColumns(ctx, s, schema, table)
	if err != nil {
		return 0, err
	}
	all, err := s.ListColumns(ctx, schema, table)
	if err != nil {
		return 0, err
	}
	// CQL literals depend on the column's type; counters need the key.
	var types, columns, quoted []string
	var keys []bool
	for _, c := range all {
		if generated[c.Name] {
			continue
		}
		types = append(types, c.TypeName)
		keys = append(keys, c.PrimaryKey)
		columns = append(columns, c.Name)
		quoted = append(quoted, ident(e, c.Name))
	}
	if len(columns) == 0 {
		return 0, nil
	}
	target := qualified(e, schema, table)
	ids, err := identityColumns(ctx, s, schema, table)
	if err != nil {
		return 0, err
	}
	before, after := identityStatements(e, target, ids, columns)
	sel := "SELECT " + strings.Join(quoted, ", ") + " FROM " + target

	w.print(comment("Data for " + table))
	for _, stmt := range before {
		w.print(stmt + ";\n")
	}
	var kinds []model.ValueKind
	// Rows read but not written yet: an INSERT may hold more rows than a batch.
	var pending []model.Row
	size := 0
	t := &insertTarget{engine: e, table: target, columns: quoted, types: types, keys: keys}
	flush := func() {
		t.kinds = kinds
		_ = writeInserts(w, t, pending)
		pending, size = nil, 0
	}
	rows, err := streamRows(ctx, s, sel, func(cols []model.ColumnInfo, batch []model.Row) error {
		if len(kinds) == 0 {
			kinds = make([]model.ValueKind, len(cols))
			for i, c := range cols {
				kinds[i] = c.Kind
			}
		}
		pending = append(pending, batch...)
		for _, row := range batch {
			for _, v := range row {
				if v != nil {
					size += len(*v)
				}
			}
		}
		if len(pending) >= rowsPerStatement(e) || size >= maxInsertBytes {
			flush()
		}
		return w.check()
	}, progress)
	if err != nil {
		return 0, err
	}
	flush()
	for _, stmt := range after {
		w.print(stmt + ";\n")
	}
	w.print("\n")
	return rows, w.check()
}

// streamRows streams the rows of sel to write, batch by batch, until the
// end or a cancel.
func streamRows(ctx context.Context, s drivers.Session, sel string, write func([]model.ColumnInfo, []model.Row) error, progress func(uint64)) (uint64, error) {
	streamCtx, stop := context.WithCancel(drivers.WithFullValues(ctx))
	defer stop()
	sink := make(chan drivers.StreamEvent, 4)
	var readErr error
	go func() {
		_, readErr = s.Stream(streamCtx, sel, sink)
		close(sink)
	}()
	var columns []model.ColumnInfo
	var rows uint64
	var writeErr error
	for ev := range sink {
		if writeErr != nil {
			// Drain until the reader sees the stop.
			continue
		}
		if ctx.Err() != nil {
			writeErr = apperr.CancelledErr()
			stop()
			continue
		}
		if ev.Columns != nil {
			columns = ev.Columns
			continue
		}
		if err := write(columns, ev.Rows); err != nil {
			writeErr = err
			stop()
			continue
		}
		rows += uint64(len(ev.Rows))
		progress(rows)
	}
	// The sink is closed after Stream returned: readErr is set.
	if writeErr != nil {
		return 0, writeErr
	}
	if readErr != nil {
		return 0, cancelledIf(ctx, readErr)
	}
	return rows, nil
}

func csvField(v string, delimiter rune) string {
	if strings.ContainsRune(v, delimiter) || strings.ContainsAny(v, "\"\n\r") {
		return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
	}
	return v
}

var jsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// jsonValue writes a cell as a JSON value: numbers, booleans and JSON
// columns as themselves, everything else as a string.
func jsonValue(kind model.ValueKind, v *string) string {
	if v == nil {
		return "null"
	}
	switch kind {
	case model.KindNumber:
		if jsonNumber.MatchString(strings.Trim(*v, " \t\n\r")) {
			return *v
		}
	case model.KindBool:
		if b, ok := truth(*v); ok {
			if b {
				return "true"
			}
			return "false"
		}
	case model.KindJSON:
		if compact, err := compactJSON(*v); err == nil {
			return compact
		}
	}
	return jsonString(*v)
}

// jsonString writes s as a JSON string, escaping what JSON requires (as
// serde_json does: no HTML escapes).
func jsonString(s string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hex[r>>4])
				b.WriteByte(hex[r&0xF])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// fileName is the file for a table's rows: the table name without
// characters that file systems reject.
func fileName(table, ext string) string {
	safe := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, table)
	return safe + "." + ext
}

// joinPath joins a folder and a file name as Rust's Path::join does on the
// platform: one separator, the folder kept as given.
func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	if last := dir[len(dir)-1]; os.IsPathSeparator(last) {
		return dir + name
	}
	return dir + string(os.PathSeparator) + name
}

func exportRows(ctx context.Context, s drivers.Session, req ExportRequest, tables []string, progress progressFunc) (*ExportSummary, error) {
	e := s.Engine()
	ext := "csv"
	if req.Format == FormatJSON {
		ext = "json"
	}
	single := len(tables) == 1 && req.Objects != nil
	if !single {
		if err := os.MkdirAll(req.Path, 0o755); err != nil {
			return nil, ioError(err)
		}
	}
	summary := newExportSummary()
	for i, table := range tables {
		path := req.Path
		if !single {
			path = joinPath(req.Path, fileName(table, ext))
		}
		out, err := createOutput(path)
		if err != nil {
			return nil, err
		}
		sel := "SELECT * FROM " + qualified(e, req.Schema, table)
		if e == model.MongoDB {
			sel = mongodb.FindAll(req.Schema, table)
		}
		rows, err := writeRows(ctx, s, req.Format, sel, out, func(n uint64) {
			progress(table, i+1, len(tables), n)
		})
		if err == nil {
			err = out.check()
		}
		if err != nil {
			out.abandon()
			return nil, err
		}
		file, err := out.finish()
		if err != nil {
			return nil, err
		}
		summary.Rows += rows
		summary.Objects++
		summary.Files = append(summary.Files, file)
	}
	if summary.Objects == 0 {
		return nil, apperr.New(apperr.Invalid, "There are no tables to export.")
	}
	return summary, nil
}

// writeRows writes the rows of sel as CSV or JSON.
func writeRows(ctx context.Context, s drivers.Session, format ExportFormat, sel string, w *output, progress func(uint64)) (uint64, error) {
	delimiter, newline := ',', "\n"
	if format == FormatCSVExcel {
		delimiter, newline = ';', "\r\n"
		w.print("\uFEFF")
	}
	if format == FormatJSON {
		w.print("[")
	}
	first := true
	rows, err := streamRows(ctx, s, sel, func(cols []model.ColumnInfo, batch []model.Row) error {
		var line strings.Builder
		if format == FormatJSON {
			keys := make([]string, len(cols))
			for i, c := range cols {
				keys[i] = jsonString(c.Name)
			}
			for _, row := range batch {
				line.Reset()
				if !first {
					line.WriteByte(',')
				}
				line.WriteString("\n  {")
				n := min(len(keys), len(row))
				for j := range n {
					if j > 0 {
						line.WriteString(", ")
					}
					line.WriteString(keys[j])
					line.WriteString(": ")
					line.WriteString(jsonValue(cols[j].Kind, row[j]))
				}
				line.WriteByte('}')
				w.print(line.String())
				first = false
			}
		} else {
			sep := string(delimiter)
			if first {
				header := make([]string, len(cols))
				for i, c := range cols {
					header[i] = csvField(c.Name, delimiter)
				}
				w.print(strings.Join(header, sep) + newline)
				first = false
			}
			for _, row := range batch {
				fields := make([]string, len(row))
				for j, v := range row {
					if v != nil {
						fields[j] = csvField(*v, delimiter)
					}
				}
				w.print(strings.Join(fields, sep) + newline)
			}
		}
		return w.check()
	}, progress)
	if err != nil {
		return 0, err
	}
	if format == FormatJSON {
		if first {
			w.print("]\n")
		} else {
			w.print("\n]\n")
		}
	}
	return rows, nil
}
