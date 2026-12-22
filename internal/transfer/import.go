package transfer

// Imports rows from a CSV or JSON file into a table. The file's encoding,
// delimiter and header are detected; columns are matched by name; values
// written the way spreadsheets in many locales write them (`1.234,56`,
// `31/12/2024`, `sim`) are converted for the column's type. Everything runs
// in one transaction: an error leaves the table as it was. Cassandra and
// ClickHouse have no transactions: their rows are inserted one statement at a
// time (ClickHouse statements hold thousands of rows), and an error leaves the
// rows written so far.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/textcodec"
)

type FileFormat string

const (
	FileCSV  FileFormat = "csv"
	FileJSON FileFormat = "json"
)

// ReadOptions is what the user can change after the preview.
type ReadOptions struct {
	// One character; nil detects it.
	Delimiter *string `json:"delimiter"`
	// nil detects it.
	Header *bool `json:"header"`
}

// Inferred is the inferred type of a file column, for a new table.
type Inferred string

const (
	InferredInteger   Inferred = "integer"
	InferredDecimal   Inferred = "decimal"
	InferredBoolean   Inferred = "boolean"
	InferredDate      Inferred = "date"
	InferredTimestamp Inferred = "timestamp"
	InferredText      Inferred = "text"
)

type ImportPreview struct {
	Format    FileFormat `json:"format"`
	Encoding  string     `json:"encoding"`
	Delimiter string     `json:"delimiter"`
	Header    bool       `json:"header"`
	Columns   []string   `json:"columns"`
	// The first rows, as they will be read.
	Rows      []model.Row `json:"rows"`
	TotalRows int         `json:"totalRows"`
	Inferred  []Inferred  `json:"inferred"`
	// Longest value per column (in characters), for text lengths.
	MaxLengths []int `json:"maxLengths"`
}

type ImportRequest struct {
	JobID     string      `json:"jobId"`
	SessionID string      `json:"sessionId"`
	Path      string      `json:"path"`
	Options   ReadOptions `json:"options"`
	Schema    string      `json:"schema"`
	Table     string      `json:"table"`
	// Delete the table's rows first (in the same transaction).
	Replace bool `json:"replace"`
}

type ImportSummary struct {
	Rows uint64 `json:"rows"`
	// File columns with no table column of the same name.
	SkippedColumns []string `json:"skippedColumns"`
}

// detectDelimiter returns the delimiter used most outside quotes in the
// first lines.
func detectDelimiter(text string) rune {
	lines := rustLines(text)
	if len(lines) > 5 {
		lines = lines[:5]
	}
	sample := strings.Join(lines, "\n")
	best, bestN := ',', 0
	for _, d := range []rune{',', ';', '\t', '|'} {
		quoted := false
		n := 0
		for _, c := range sample {
			if c == '"' {
				quoted = !quoted
			}
			if !quoted && c == d {
				n++
			}
		}
		if n > bestN {
			best, bestN = d, n
		}
	}
	return best
}

// parseCSV reads RFC 4180 records: quoted fields may hold delimiters, quotes
// (doubled) and line breaks.
func parseCSV(text string, delimiter rune) [][]string {
	var records [][]string
	var record []string
	var field strings.Builder
	quoted, any := false, false
	peek := func(i int) rune {
		if i >= len(text) {
			return -1
		}
		r, _ := utf8.DecodeRuneInString(text[i:])
		return r
	}
	blank := func(r []string) bool { return len(r) == 1 && r[0] == "" }
	for i := 0; i < len(text); {
		c, size := utf8.DecodeRuneInString(text[i:])
		i += size
		any = true
		switch {
		case quoted:
			if c == '"' {
				if peek(i) == '"' {
					field.WriteByte('"')
					i++
				} else {
					quoted = false
				}
			} else {
				field.WriteRune(c)
			}
		case c == '"' && field.Len() == 0:
			quoted = true
		case c == delimiter:
			record = append(record, field.String())
			field.Reset()
		case c == '\n' || c == '\r':
			if c == '\r' && peek(i) == '\n' {
				i++
			}
			record = append(record, field.String())
			field.Reset()
			if !blank(record) {
				records = append(records, record)
			}
			record = nil
			any = false
		default:
			field.WriteRune(c)
		}
	}
	if any || field.Len() > 0 || len(record) > 0 {
		record = append(record, field.String())
		if !blank(record) {
			records = append(records, record)
		}
	}
	return records
}

const notAnObject = "Each JSON item must be an object with one key per column."

// field is one key of a JSON record with its value kept as the text it was
// written in: parsing numbers into float64 would cut NUMERIC, BIGINT and
// varint values to 17 digits.
type field struct {
	key   string
	value *string
}

// isNonObjectStart reports whether a JSON value starting with b is a valid
// start of something other than an object (a type error, not a syntax one).
func isNonObjectStart(b byte) bool {
	return b == '[' || b == '"' || b == '-' || (b >= '0' && b <= '9') || b == 't' || b == 'f' || b == 'n'
}

func firstByte(raw []byte) byte {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 {
		return 0
	}
	return raw[0]
}

// parseRecord reads one JSON object (already validated) as its fields in
// order. As in a JSON object, the last of repeated keys wins.
func parseRecord(raw []byte) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil { // {
		return nil, err
	}
	var fields []field
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		v, err := rawText(value)
		if err != nil {
			return nil, err
		}
		found := false
		for i := range fields {
			if fields[i].key == key {
				fields[i].value = v
				found = true
				break
			}
		}
		if !found {
			fields = append(fields, field{key: key, value: v})
		}
	}
	return fields, nil
}

// rawText is a raw JSON value as the text of the cell: strings unescaped,
// numbers as written, null as no value, arrays, objects and booleans
// compact.
func rawText(raw []byte) (*string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty value")
	}
	switch b := raw[0]; {
	case b == '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return &s, nil
	case b == '-' || (b >= '0' && b <= '9'):
		s := string(raw)
		return &s, nil
	case string(raw) == "null":
		return nil, nil
	}
	s, err := compactJSON(string(raw))
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// compactJSON validates a JSON text and removes its insignificant spaces.
func compactJSON(v string) (string, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(v)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// parseJSON reads the columns and rows of a JSON array of objects, or of one
// object per line, every value as text.
func parseJSON(text string) ([]string, []model.Row, error) {
	var records [][]field
	if strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "[") {
		invalid := func(err error) error {
			return apperr.Invalidf("The JSON file is not valid: %v", err)
		}
		dec := json.NewDecoder(strings.NewReader(text))
		if _, err := dec.Token(); err != nil { // [
			return nil, nil, invalid(err)
		}
		for dec.More() {
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return nil, nil, invalid(err)
			}
			if firstByte(raw) != '{' {
				return nil, nil, apperr.New(apperr.Invalid, notAnObject)
			}
			rec, err := parseRecord(raw)
			if err != nil {
				return nil, nil, invalid(err)
			}
			records = append(records, rec)
		}
		if _, err := dec.Token(); err != nil { // ]
			return nil, nil, invalid(err)
		}
		if _, err := dec.Token(); err != io.EOF {
			if err == nil {
				err = errors.New("trailing characters")
			}
			return nil, nil, invalid(err)
		}
	} else {
		n := 0
		for _, l := range rustLines(text) {
			if strings.TrimSpace(l) == "" {
				continue
			}
			n++
			lineErr := func(err error) error {
				return apperr.Invalidf("Line %d is not valid JSON: %v", n, err)
			}
			first := firstByte([]byte(l))
			if first != '{' && isNonObjectStart(first) {
				return nil, nil, apperr.New(apperr.Invalid, notAnObject)
			}
			var raw json.RawMessage
			if err := json.Unmarshal([]byte(l), &raw); err != nil {
				return nil, nil, lineErr(err)
			}
			rec, err := parseRecord(raw)
			if err != nil {
				return nil, nil, lineErr(err)
			}
			records = append(records, rec)
		}
	}
	columns := []string{}
	index := map[string]int{}
	for _, rec := range records {
		for _, f := range rec {
			if _, ok := index[f.key]; !ok {
				index[f.key] = len(columns)
				columns = append(columns, f.key)
			}
		}
	}
	rows := make([]model.Row, len(records))
	for i, rec := range records {
		row := make(model.Row, len(columns))
		for _, f := range rec {
			row[index[f.key]] = f.value
		}
		rows[i] = row
	}
	return columns, rows, nil
}

// looksLikeHeader reports whether the first record names the columns: no
// value in it is empty, a number or a date, and no name repeats.
func looksLikeHeader(first []string) bool {
	seen := map[string]bool{}
	for _, v := range first {
		if strings.TrimSpace(v) == "" {
			return false
		}
		if k, ok := inferOne(v); ok && (k == InferredInteger || k == InferredDecimal || k == InferredDate || k == InferredTimestamp) {
			return false
		}
	}
	for _, v := range first {
		k := strings.ToLower(strings.TrimSpace(v))
		if seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}

type fileData struct {
	format    FileFormat
	encoding  string
	delimiter rune
	header    bool
	columns   []string
	rows      []model.Row
}

func readFile(path string, options ReadOptions) (*fileData, error) {
	var delimiter rune = -1
	if options.Delimiter != nil {
		d := *options.Delimiter
		if utf8.RuneCountInString(d) != 1 {
			return nil, apperr.Invalidf("The delimiter must be one character, not %q.", d)
		}
		delimiter, _ = utf8.DecodeRuneInString(d)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, ioError(err)
	}
	content, encoding := textcodec.Decode(raw)
	raw = nil
	lower := strings.ToLower(path)
	trimmed := strings.TrimLeftFunc(content, unicode.IsSpace)
	if strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".ndjson") ||
		strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		columns, rows, err := parseJSON(content)
		if err != nil {
			return nil, err
		}
		return &fileData{format: FileJSON, encoding: encoding, delimiter: ',', header: true, columns: columns, rows: rows}, nil
	}
	if delimiter < 0 {
		delimiter = detectDelimiter(content)
	}
	records := parseCSV(content, delimiter)
	content = ""
	var header bool
	if options.Header != nil {
		header = *options.Header
	} else {
		header = len(records) > 0 && looksLikeHeader(records[0])
	}
	width := 0
	for _, r := range records {
		width = max(width, len(r))
	}
	columns := make([]string, width)
	if header && len(records) > 0 {
		for i := range columns {
			name := ""
			if i < len(records[0]) {
				name = strings.TrimSpace(records[0][i])
			}
			if name == "" {
				name = "column_" + strconv.Itoa(i+1)
			}
			columns[i] = name
		}
		records = records[1:]
	} else {
		for i := range columns {
			columns[i] = "column_" + strconv.Itoa(i+1)
		}
	}
	rows := make([]model.Row, len(records))
	for i, r := range records {
		row := make(model.Row, width)
		for j, v := range r {
			row[j] = &v
		}
		rows[i] = row
	}
	return &fileData{format: FileCSV, encoding: encoding, delimiter: delimiter, header: header, columns: columns, rows: rows}, nil
}

func inferOne(v string) (Inferred, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	// Leading zeros (codes, postal codes) stay text.
	digits := strings.TrimPrefix(v, "-")
	if len(digits) > 1 && digits[0] == '0' && !strings.HasPrefix(digits, "0.") && !strings.HasPrefix(digits, "0,") {
		return InferredText, true
	}
	if digits != "" && allDigits(digits) {
		if len(digits) <= 18 {
			return InferredInteger, true
		}
		return InferredDecimal, true
	}
	if _, ok := number(v); ok {
		return InferredDecimal, true
	}
	if t, ok := temporal(v); ok {
		if len(t) == 10 {
			return InferredDate, true
		}
		return InferredTimestamp, true
	}
	if l := strings.ToLower(v); l == "true" || l == "false" {
		return InferredBoolean, true
	}
	return InferredText, true
}

// infer returns the narrowest type that holds every value of a column.
func infer(rows []model.Row, col int) Inferred {
	var kind Inferred
	for _, r := range rows {
		if col >= len(r) || r[col] == nil {
			continue
		}
		k, ok := inferOne(*r[col])
		if !ok {
			continue
		}
		switch {
		case kind == "":
			kind = k
		case kind == k:
		case (kind == InferredInteger && k == InferredDecimal) || (kind == InferredDecimal && k == InferredInteger):
			kind = InferredDecimal
		case (kind == InferredDate && k == InferredTimestamp) || (kind == InferredTimestamp && k == InferredDate):
			kind = InferredTimestamp
		default:
			kind = InferredText
		}
		if kind == InferredText {
			break
		}
	}
	if kind == "" {
		return InferredText
	}
	return kind
}

// PreviewFile reads a CSV or JSON file and shows how it will be imported.
func PreviewFile(path string, options ReadOptions) (*ImportPreview, error) {
	data, err := readFile(path, options)
	if err != nil {
		return nil, err
	}
	n := len(data.columns)
	p := &ImportPreview{
		Format:     data.format,
		Encoding:   data.encoding,
		Delimiter:  string(data.delimiter),
		Header:     data.header,
		Columns:    data.columns,
		TotalRows:  len(data.rows),
		Inferred:   make([]Inferred, n),
		MaxLengths: make([]int, n),
	}
	for c := range n {
		p.Inferred[c] = infer(data.rows, c)
		for _, r := range data.rows {
			if c < len(r) && r[c] != nil {
				p.MaxLengths[c] = max(p.MaxLengths[c], utf8.RuneCountInString(*r[c]))
			}
		}
	}
	p.Rows = data.rows[:min(20, len(data.rows))]
	if p.Rows == nil {
		p.Rows = []model.Row{}
	}
	return p, nil
}

// number reads `1.234,56`, `1,234.56`, `12,5` and ` 7 ` as `1234.56`,
// `1234.56`, `12.5`, `7`.
func number(v string) (string, bool) {
	v = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, v)
	comma, dot := strings.LastIndex(v, ","), strings.LastIndex(v, ".")
	var normal string
	switch {
	case comma >= 0 && dot >= 0 && comma > dot:
		normal = strings.ReplaceAll(strings.ReplaceAll(v, ".", ""), ",", ".")
	case comma >= 0 && dot >= 0:
		normal = strings.ReplaceAll(v, ",", "")
	case comma >= 0 && strings.Count(v, ",") == 1:
		normal = strings.ReplaceAll(v, ",", ".")
	case comma >= 0:
		return "", false
	default:
		normal = v
	}
	body := stripSign(normal)
	if body == "" || strings.Count(body, ".") > 1 {
		return "", false
	}
	anyDigit := false
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case c >= '0' && c <= '9':
			anyDigit = true
		case c == '.':
		default:
			return "", false
		}
	}
	if !anyDigit {
		return "", false
	}
	return normal, true
}

// temporal reads `31/12/2024 [23:59[:59]]` and ISO dates with a `T` as
// `2024-12-31 23:59:59`.
func temporal(v string) (string, bool) {
	v = strings.TrimSpace(v)
	date, timePart, hasTime := v, "", false
	if i := strings.IndexAny(v, " T"); i >= 0 {
		date, timePart, hasTime = v[:i], strings.TrimRight(v[i+1:], "Z"), true
	}
	var iso string
	if len(date) == 10 && date[4] == '-' && date[7] == '-' {
		iso = date
	} else {
		parts := strings.Split(date, "/")
		if len(parts) != 3 || len(parts[2]) != 4 || len(parts[0]) > 2 || len(parts[1]) > 2 {
			return "", false
		}
		d, err1 := strconv.ParseUint(parts[0], 10, 32)
		m, err2 := strconv.ParseUint(parts[1], 10, 32)
		if err1 != nil || err2 != nil || d < 1 || d > 31 || m < 1 || m > 12 {
			return "", false
		}
		iso = fmt.Sprintf("%s-%02d-%02d", parts[2], m, d)
	}
	for i := 0; i < len(iso); i++ {
		if i == 4 || i == 7 {
			if iso[i] != '-' {
				return "", false
			}
		} else if iso[i] < '0' || iso[i] > '9' {
			return "", false
		}
	}
	if !hasTime {
		return iso, true
	}
	t := timePart
	if len(t) == 5 {
		t += ":00"
	}
	if len(t) >= 8 && t[2] == ':' && t[5] == ':' {
		return iso + " " + t, true
	}
	return "", false
}

// convert turns a file value into what the column expects. Empty values
// are NULL.
func convert(kind model.ValueKind, v *string) *string {
	if v == nil || strings.TrimSpace(*v) == "" {
		return nil
	}
	switch kind {
	case model.KindNumber:
		if n, ok := number(*v); ok {
			return &n
		}
	case model.KindTemporal:
		if t, ok := temporal(*v); ok {
			return &t
		}
	}
	return v
}

// clickhouseImport makes the server read dates with an offset or a fraction.
const clickhouseImport = "date_time_input_format = 'best_effort'"

// Import loads the file of req into its table, in one transaction (row by
// row on Cassandra, by batches of rows on ClickHouse and of documents on
// MongoDB: see mongodb.go). ctx cancels it (see Jobs); report receives
// progress (may be nil).
func Import(ctx context.Context, s drivers.Session, req ImportRequest, report func(Progress)) (*ImportSummary, error) {
	if ms, ok := s.(*mongodb.Session); ok {
		return importMongo(ctx, ms, req, report)
	}
	e := s.Engine()
	data, err := readFile(req.Path, req.Options)
	if err != nil {
		return nil, err
	}
	tableColumns, err := s.ListColumns(ctx, req.Schema, req.Table)
	if err != nil {
		return nil, err
	}
	if len(tableColumns) == 0 {
		return nil, apperr.NotFoundf("%s.%s was not found.", req.Schema, req.Table)
	}
	generated, err := generatedColumns(ctx, s, req.Schema, req.Table)
	if err != nil {
		return nil, err
	}
	// File column → table column, matched by name ignoring case, spaces,
	// underscores and hyphens.
	key := func(n string) string {
		return strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(n)))
	}
	byName := map[string]model.DbColumn{}
	for _, c := range tableColumns {
		if !generated[c.Name] {
			byName[key(c.Name)] = c
		}
	}
	type match struct {
		file   int
		column model.DbColumn
	}
	var used []match
	skipped := []string{}
	for i, name := range data.columns {
		c, ok := byName[key(name)]
		taken := false
		for _, u := range used {
			taken = taken || u.column.Name == c.Name
		}
		if ok && !taken {
			used = append(used, match{i, c})
		} else {
			skipped = append(skipped, name)
		}
	}
	if len(used) == 0 {
		return nil, apperr.Invalidf("No column of the file matches a column of %s. The file has: %s.",
			req.Table, strings.Join(data.columns, ", "))
	}

	target := qualified(e, req.Schema, req.Table)
	names := make([]string, len(used))
	quoted := make([]string, len(used))
	kinds := make([]model.ValueKind, len(used))
	types := make([]string, len(used))
	keys := make([]bool, len(used))
	for i, u := range used {
		names[i] = u.column.Name
		quoted[i] = ident(e, u.column.Name)
		kinds[i] = columnKind(e, u.column.TypeName)
		types[i] = u.column.TypeName
		keys[i] = u.column.PrimaryKey
	}
	ids, err := identityColumns(ctx, s, req.Schema, req.Table)
	if err != nil {
		return nil, err
	}
	before, after := identityStatements(e, target, ids, names)

	run := func(sql string) error {
		_, err := s.Execute(ctx, model.ExecRequest{SQL: sql, MaxRows: 0})
		return cancelledIf(ctx, err)
	}
	// Ending the transaction and restoring autocommit must happen even
	// after a cancel.
	cleanup := context.WithoutCancel(ctx)
	// CQL has no transactions (SetAutocommit(false) is an error there), and
	// the INSERTs are not wrapped in BEGIN BATCH either: a batch spanning
	// partitions is an anti-pattern. Each row is its own statement; the
	// chunks only group the progress reports. ClickHouse has none either; each
	// INSERT of a chunk is all or nothing.
	transactional := e != model.Cassandra && e != model.ClickHouse
	wasAutocommit := transactional && s.TxState().Autocommit
	if wasAutocommit {
		if _, err := s.SetAutocommit(ctx, false); err != nil {
			return nil, err
		}
	}
	progress := reporter(req.JobID, report)
	done, outcome := func() (int, error) {
		// Oracle commits the identity changes (DDL) on its own; everything
		// else is undone together on error.
		for _, stmt := range before {
			if err := run(stmt); err != nil {
				return 0, err
			}
		}
		if req.Replace {
			// CQL cannot DELETE without a key, and ClickHouse rewrites the
			// table to do it.
			clear := "DELETE FROM"
			switch e {
			case model.Cassandra:
				clear = "TRUNCATE"
			case model.ClickHouse:
				clear = "TRUNCATE TABLE"
			}
			if err := run(clear + " " + target); err != nil {
				return 0, err
			}
		}
		t := &insertTarget{engine: e, table: target, columns: quoted, kinds: kinds, types: types, keys: keys}
		if e == model.ClickHouse {
			t.settings, t.token = clickhouseImport, rand.Text()
		}
		chunkRows := max(rowsPerInsert, rowsPerStatement(e))
		header := 0
		if data.header {
			header = 1
		}
		done := 0
		for start := 0; start < len(data.rows); start += chunkRows {
			if ctx.Err() != nil {
				return done, apperr.CancelledErr()
			}
			chunk := data.rows[start:min(start+chunkRows, len(data.rows))]
			rows := make([]model.Row, len(chunk))
			for i, r := range chunk {
				row := make(model.Row, len(used))
				for j, u := range used {
					var v *string
					if u.file < len(r) {
						v = r[u.file]
					}
					row[j] = convert(kinds[j], v)
				}
				rows[i] = row
			}
			for _, stmt := range insertStatements(t, rows) {
				if err := run(stmt); err != nil {
					if apperr.From(err).Kind == apperr.Cancelled {
						return done, err
					}
					first := done + 1 + header
					ae := *apperr.From(err)
					ae.Message = fmt.Sprintf("Rows %d–%d of the file: %s", first, first+len(rows)-1, ae.Message)
					return done, &ae
				}
			}
			done += len(rows)
			progress(req.Table, 1, 1, uint64(done))
		}
		for _, stmt := range after {
			if err := run(stmt); err != nil {
				return done, err
			}
		}
		return done, nil
	}()
	var finish error
	if transactional {
		_, finish = s.EndTransaction(cleanup, outcome == nil)
	}
	if wasAutocommit {
		_, _ = s.SetAutocommit(cleanup, true)
	}
	if outcome != nil {
		return nil, outcome
	}
	if finish != nil {
		return nil, finish
	}
	return &ImportSummary{Rows: uint64(done), SkippedColumns: skipped}, nil
}
