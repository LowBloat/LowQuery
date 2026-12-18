package mongodb

// Runs a parsed command: each method becomes the server command it stands
// for, and the reply becomes a table.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// table gathers documents as rows: a column per top-level field, in the
// order the fields first appear.
type table struct {
	names []string
	index map[string]int
	// types seen per column, in order, null and missing left out.
	types [][]bson.Type
	rows  [][]bson.RawValue
	// fixed keeps the columns as they are: fields not among them are left
	// out (Stream, whose columns are sent first).
	fixed bool
}

func newTable() *table { return &table{index: map[string]int{}} }

func (t *table) column(name string) int {
	if i, ok := t.index[name]; ok {
		return i
	}
	if t.fixed {
		return -1
	}
	t.index[name] = len(t.names)
	t.names = append(t.names, name)
	t.types = append(t.types, nil)
	for i := range t.rows {
		t.rows[i] = append(t.rows[i], bson.RawValue{})
	}
	return len(t.names) - 1
}

func (t *table) add(doc bson.Raw) error {
	elems, err := doc.Elements()
	if err != nil {
		return apperr.Internalf("Invalid document from the server: %v", err)
	}
	row := make([]bson.RawValue, len(t.names), max(len(t.names), len(elems)))
	for _, e := range elems {
		i := t.column(e.Key())
		if i < 0 {
			continue
		}
		if i >= len(row) {
			row = append(row, make([]bson.RawValue, i+1-len(row))...)
		}
		v := e.Value()
		row[i] = v
		if v.Type != bson.TypeNull && v.Type != bson.TypeUndefined {
			if !containsType(t.types[i], v.Type) {
				t.types[i] = append(t.types[i], v.Type)
			}
		}
	}
	if len(row) < len(t.names) {
		row = append(row, make([]bson.RawValue, len(t.names)-len(row))...)
	}
	t.rows = append(t.rows, row)
	return nil
}

func containsType(types []bson.Type, t bson.Type) bool {
	for _, x := range types {
		if x == t {
			return true
		}
	}
	return false
}

// typeName is the column's type: one $type name, several joined by |, or
// null when no value was seen.
func (t *table) typeName(i int) string {
	if len(t.types[i]) == 0 {
		return "null"
	}
	names := make([]string, len(t.types[i]))
	for j, ty := range t.types[i] {
		names[j] = typeName(ty)
	}
	return strings.Join(names, "|")
}

func (t *table) kind(i int) model.ValueKind {
	types := t.types[i]
	if len(types) == 0 {
		return model.KindText
	}
	k := kindOf(types[0])
	for _, ty := range types[1:] {
		if kindOf(ty) != k {
			return model.KindText
		}
	}
	return k
}

func (t *table) columns() []model.ColumnInfo {
	cols := make([]model.ColumnInfo, len(t.names))
	for i, n := range t.names {
		cols[i] = model.ColumnInfo{Name: n, TypeName: t.typeName(i), Kind: t.kind(i)}
	}
	return cols
}

func (t *table) cells(f formatter) []model.Row {
	out := make([]model.Row, len(t.rows))
	for r, row := range t.rows {
		cells := make(model.Row, len(t.names))
		for i := range t.names {
			if i < len(row) && row[i].Type != 0 {
				cells[i] = f.cell(row[i])
			}
		}
		out[r] = cells
	}
	return out
}

// result is the table as a result.
func (t *table) result(f formatter) *model.ExecResult {
	return &model.ExecResult{Columns: t.columns(), Rows: t.cells(f)}
}

// query is a find or aggregate ready to send.
type query struct {
	method string
	coll   string
	// The command, row limit included.
	command bson.D
	// The parts of a find, for edits and Stream.
	filter     any
	projection any
	sort       any
	skip       any
	pipeline   bson.A
	// The limit the user asked for; 0 none.
	userLimit int64
	// Limit the command asks the server for; 0 none.
	limit int64
	// .explain(verbosity)
	explain string
	// .count(), .itcount(), .size()
	count bool
}

// buildQuery turns find, findOne and aggregate with their cursor methods
// into a command. maxRows > 0 caps the rows at maxRows + 1.
func buildQuery(st *statement, maxRows int) (*query, error) {
	m := st.method
	q := &query{method: m.name, coll: st.coll}
	var opts bson.D
	switch m.name {
	case "find", "findOne":
		if len(m.args) > 3 {
			return nil, argErr(m, "takes a filter, a projection and options")
		}
		filter, err := docArg(m, 0, "filter")
		if err != nil {
			return nil, err
		}
		q.filter = filter
		if len(m.args) > 1 && m.args[1] != nil {
			proj, err := docArg(m, 1, "projection")
			if err != nil {
				return nil, err
			}
			q.projection = proj
		}
		if len(m.args) > 2 && m.args[2] != nil {
			if opts, err = docArg(m, 2, "options"); err != nil {
				return nil, err
			}
		}
		if m.name == "findOne" {
			q.userLimit = 1
		}
	case "aggregate":
		if len(m.args) == 0 {
			q.pipeline = bson.A{}
		} else if arr, ok := m.args[0].(bson.A); ok {
			q.pipeline = arr
			if len(m.args) > 1 && m.args[1] != nil {
				var err error
				if opts, err = docArg(m, 1, "options"); err != nil {
					return nil, err
				}
			}
			if len(m.args) > 2 {
				return nil, argErr(m, "takes a pipeline and options")
			}
		} else {
			// aggregate(stage, stage, ...), as older shells allowed.
			for i := range m.args {
				d, err := docArg(m, i, "stage")
				if err != nil {
					return nil, err
				}
				q.pipeline = append(q.pipeline, d)
			}
		}
		for i, s := range q.pipeline {
			if _, ok := s.(bson.D); !ok {
				return nil, fmt.Errorf("Stage %d of the pipeline is not a document.", i+1)
			}
		}
	default:
		return nil, fmt.Errorf("%s is not a query.", m.name)
	}

	// Options of find given as the third argument, and cursor methods.
	extra := bson.D{}
	for _, e := range opts {
		switch e.Key {
		case "limit":
			n, err := integerArg(e.Value, 64)
			if err != nil {
				return nil, fmt.Errorf("limit: %v", err)
			}
			q.userLimit = abs(n)
		case "sort":
			q.sort = e.Value
		case "skip":
			q.skip = e.Value
		case "projection":
			q.projection = e.Value
		default:
			extra = append(extra, e)
		}
	}
	for _, c := range st.chain {
		switch c.name {
		case "toArray", "pretty", "readPref", "noCursorTimeout":
			// Display and cursor details: nothing to send.
		case "explain":
			q.explain = "queryPlanner"
			if s, ok := stringArg(c.args, 0); ok {
				q.explain = s
			} else if b, ok := c.arg(0).(bool); ok && b {
				q.explain = "allPlansExecution"
			}
		case "count", "itcount", "size":
			q.count = true
		case "limit":
			if m.name == "aggregate" {
				return nil, chainErr(c, "aggregate")
			}
			n, err := integerArg(c.arg(0), 64)
			if err != nil {
				return nil, fmt.Errorf("limit: %v", err)
			}
			q.userLimit = abs(n)
		case "sort", "skip", "projection", "project", "hint", "collation", "maxTimeMS", "batchSize",
			"comment", "min", "max", "allowDiskUse", "showRecordId", "returnKey", "let":
			if m.name == "aggregate" {
				return nil, chainErr(c, "aggregate")
			}
			if len(c.args) > 1 {
				return nil, argErr(c, "takes one argument")
			}
			v := c.arg(0)
			switch c.name {
			case "sort":
				q.sort = v
			case "skip":
				q.skip = v
			case "projection", "project":
				q.projection = v
			case "allowDiskUse", "showRecordId", "returnKey":
				if v == nil {
					v = true
				}
				extra = setKey(extra, c.name, v)
			default:
				extra = setKey(extra, c.name, v)
			}
		case "forEach", "map", "next", "hasNext", "tryNext", "filter", "reduce":
			return nil, fmt.Errorf("%s takes a JavaScript function, which the editor does not run. Use an aggregation pipeline instead.", c.name)
		default:
			return nil, fmt.Errorf("Unknown cursor method %s.", c.name)
		}
	}

	if m.name == "aggregate" {
		cmd := bson.D{{Key: "aggregate", Value: st.coll}, {Key: "pipeline", Value: q.pipeline}}
		cursor := bson.D{}
		for _, e := range extra {
			if e.Key == "batchSize" {
				cursor = append(cursor, e)
				continue
			}
			if e.Key == "cursor" {
				if d, ok := e.Value.(bson.D); ok {
					cursor = d
				}
				continue
			}
			cmd = append(cmd, e)
		}
		cmd = append(cmd, bson.E{Key: "cursor", Value: cursor})
		q.command = cmd
		if !writesOut(q.pipeline) && q.explain == "" && !q.count && maxRows > 0 {
			q.limit = int64(maxRows) + 1
			q.command = setKey(cmd, "pipeline", append(append(bson.A{}, q.pipeline...), bson.D{{Key: "$limit", Value: q.limit}}))
		}
		return q, nil
	}

	cmd := bson.D{{Key: "find", Value: st.coll}, {Key: "filter", Value: q.filter}}
	if q.projection != nil {
		cmd = append(cmd, bson.E{Key: "projection", Value: q.projection})
	}
	if q.sort != nil {
		cmd = append(cmd, bson.E{Key: "sort", Value: q.sort})
	}
	if q.skip != nil {
		cmd = append(cmd, bson.E{Key: "skip", Value: q.skip})
	}
	cmd = append(cmd, extra...)
	q.limit = q.userLimit
	if maxRows > 0 && q.explain == "" && (q.limit == 0 || q.limit > int64(maxRows)+1) {
		q.limit = int64(maxRows) + 1
	}
	if q.limit > 0 {
		cmd = append(cmd, bson.E{Key: "limit", Value: q.limit})
		if !hasKey(cmd, "batchSize") && q.limit <= 1000 {
			cmd = append(cmd, bson.E{Key: "batchSize", Value: q.limit})
		}
	}
	if q.userLimit == 1 && m.name == "findOne" {
		cmd = append(cmd, bson.E{Key: "singleBatch", Value: true})
	}
	q.command = cmd
	return q, nil
}

// withLimit is the command reading at most n documents.
func (q *query) withLimit(n int64) bson.D {
	if q.method == "aggregate" {
		return setKey(q.command, "pipeline", append(append(bson.A{}, q.pipeline...), bson.D{{Key: "$limit", Value: n}}))
	}
	if q.userLimit > 0 && q.userLimit < n {
		n = q.userLimit
	}
	cmd := setKey(q.command, "limit", n)
	return setKey(cmd, "batchSize", min(n, 1000))
}

// stages is the find as aggregation stages, for counts and field lists.
func (q *query) stages() bson.A {
	if q.method == "aggregate" {
		return append(bson.A{}, q.pipeline...)
	}
	stages := bson.A{}
	if q.filter != nil {
		stages = append(stages, bson.D{{Key: "$match", Value: q.filter}})
	}
	if q.sort != nil {
		stages = append(stages, bson.D{{Key: "$sort", Value: q.sort}})
	}
	if q.skip != nil {
		stages = append(stages, bson.D{{Key: "$skip", Value: q.skip}})
	}
	if q.userLimit > 0 {
		stages = append(stages, bson.D{{Key: "$limit", Value: q.userLimit}})
	}
	if q.projection != nil {
		stages = append(stages, bson.D{{Key: "$project", Value: q.projection}})
	}
	return stages
}

// keysCommand lists the distinct top-level field names of the result.
func (q *query) keysCommand(coll string) bson.D {
	stages := append(q.stages(),
		bson.D{{Key: "$project", Value: bson.D{{Key: "_k", Value: bson.D{{Key: "$map", Value: bson.D{
			{Key: "input", Value: bson.D{{Key: "$objectToArray", Value: "$$ROOT"}}},
			{Key: "in", Value: "$$this.k"},
		}}}}}}},
		bson.D{{Key: "$unwind", Value: "$_k"}},
		bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: "$_k"}}}},
	)
	return bson.D{{Key: "aggregate", Value: coll}, {Key: "pipeline", Value: stages},
		{Key: "allowDiskUse", Value: true}, {Key: "cursor", Value: bson.D{}}}
}

// writesOut reports whether a pipeline ends with $out or $merge, which
// take no $limit after them.
func writesOut(pipeline bson.A) bool {
	if len(pipeline) == 0 {
		return false
	}
	last, ok := pipeline[len(pipeline)-1].(bson.D)
	return ok && len(last) > 0 && (last[0].Key == "$out" || last[0].Key == "$merge")
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func setKey(d bson.D, key string, v any) bson.D {
	out := make(bson.D, 0, len(d)+1)
	found := false
	for _, e := range d {
		if e.Key == key {
			out = append(out, bson.E{Key: key, Value: v})
			found = true
			continue
		}
		out = append(out, e)
	}
	if !found {
		out = append(out, bson.E{Key: key, Value: v})
	}
	return out
}

func hasKey(d bson.D, key string) bool {
	for _, e := range d {
		if e.Key == key {
			return true
		}
	}
	return false
}

func lookup(d bson.D, key string) (any, bool) {
	for _, e := range d {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

func argErr(c call, what string) error {
	return &syntaxError{pos: c.pos, msg: fmt.Sprintf("%s %s.", c.name, what)}
}

func chainErr(c call, method string) error {
	return &syntaxError{pos: c.pos, msg: fmt.Sprintf("%s cannot follow %s; add the stage to the pipeline instead.", c.name, method)}
}

// docArg reads a document argument; a missing or null one is {}.
func docArg(c call, i int, what string) (bson.D, error) {
	v := c.arg(i)
	if v == nil {
		return bson.D{}, nil
	}
	d, ok := v.(bson.D)
	if !ok {
		return nil, argErr(c, "takes a document as the "+what)
	}
	return d, nil
}

// run executes a statement.
func (s *Session) run(ctx context.Context, st *statement, maxRows int, f formatter) (*model.ExecResult, error) {
	switch st.kind {
	case stShow:
		return s.show(ctx, st.word, f)
	case stUse:
		if err := validDatabaseName(st.word); err != nil {
			return nil, err
		}
		s.dbMu.Lock()
		s.db = st.word
		s.dbMu.Unlock()
		return &model.ExecResult{Notices: []string{"switched to db " + st.word}}, nil
	case stDatabase:
		return s.runDatabase(ctx, st, maxRows, f)
	}
	return s.runCollection(ctx, st, maxRows, f)
}

func validDatabaseName(name string) error {
	if len(name) > 63 || strings.ContainsAny(name, "/\\. \"$*<>:|?\x00") {
		return apperr.Invalidf("Invalid database name: %s", name)
	}
	return nil
}

func (s *Session) show(ctx context.Context, what string, f formatter) (*model.ExecResult, error) {
	db := s.database()
	switch what {
	case "dbs":
		raw, err := s.command(ctx, "admin", bson.D{{Key: "listDatabases", Value: 1}, {Key: "authorizedDatabases", Value: true}})
		if err != nil {
			return nil, err
		}
		return arrayResult(raw, "databases", f)
	case "collections":
		names, err := s.collectionInfos(ctx, db, bson.D{})
		if err != nil {
			return nil, err
		}
		t := &model.ExecResult{Columns: []model.ColumnInfo{
			{Name: "name", TypeName: "string", Kind: model.KindText},
			{Name: "type", TypeName: "string", Kind: model.KindText},
		}}
		for _, n := range names {
			t.Rows = append(t.Rows, model.Row{model.Str(n.name), model.Str(n.kind)})
		}
		return t, nil
	case "users":
		raw, err := s.command(ctx, db, bson.D{{Key: "usersInfo", Value: 1}})
		if err != nil {
			return nil, err
		}
		return arrayResult(raw, "users", f)
	case "roles":
		raw, err := s.command(ctx, db, bson.D{{Key: "rolesInfo", Value: 1}})
		if err != nil {
			return nil, err
		}
		return arrayResult(raw, "roles", f)
	}
	return nil, apperr.Invalidf("show %s is not supported.", what)
}

// command runs a command and returns its reply.
func (s *Session) command(ctx context.Context, db string, cmd bson.D) (bson.Raw, error) {
	raw, err := s.client.Database(db).RunCommand(ctx, cmd).Raw()
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// cursorResult reads the documents of a cursor command, at most maxRows
// (0 = all).
func (s *Session) cursorResult(ctx context.Context, db string, cmd bson.D, maxRows int, f formatter) (*model.ExecResult, *table, error) {
	cur, err := s.client.Database(db).RunCommandCursor(ctx, cmd)
	if err != nil {
		return nil, nil, err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	t := newTable()
	truncated := false
	for cur.Next(ctx) {
		if maxRows > 0 && len(t.rows) >= maxRows {
			truncated = true
			break
		}
		if err := t.add(cur.Current); err != nil {
			return nil, nil, err
		}
	}
	if err := cur.Err(); err != nil {
		return nil, nil, err
	}
	r := t.result(f)
	r.Truncated = truncated
	return r, t, nil
}

// arrayResult shows the documents of an array field of a reply as rows.
func arrayResult(raw bson.Raw, field string, f formatter) (*model.ExecResult, error) {
	t := newTable()
	if arr, ok := raw.Lookup(field).ArrayOK(); ok {
		values, _ := arr.Values()
		for _, v := range values {
			if doc, ok := v.DocumentOK(); ok {
				if err := t.add(doc); err != nil {
					return nil, err
				}
			}
		}
	}
	return t.result(f), nil
}

// vertical shows a document as field/value rows, the way a command's reply
// reads best.
func vertical(raw bson.Raw, f formatter) *model.ExecResult {
	r := &model.ExecResult{Columns: []model.ColumnInfo{
		{Name: "field", TypeName: "string", Kind: model.KindText},
		{Name: "value", TypeName: "", Kind: model.KindText},
	}}
	elems, _ := raw.Elements()
	for _, e := range elems {
		v := e.Value()
		var cell *string
		if v.Type != bson.TypeNull && v.Type != bson.TypeUndefined {
			cell = f.cell(v)
		}
		r.Rows = append(r.Rows, model.Row{model.Str(e.Key()), cell})
	}
	return r
}

func scalar(name string, v *string, kind model.ValueKind, typ string) *model.ExecResult {
	return &model.ExecResult{
		Columns: []model.ColumnInfo{{Name: name, TypeName: typ, Kind: kind}},
		Rows:    []model.Row{{v}},
	}
}

// commandReply runs a command given in the editor: cursor commands show
// their documents, the others their reply as field/value rows.
func (s *Session) commandReply(ctx context.Context, db string, cmd bson.D, maxRows int, f formatter) (*model.ExecResult, error) {
	if len(cmd) == 0 {
		return nil, apperr.New(apperr.Invalid, "The command is empty.")
	}
	switch cmd[0].Key {
	case "find", "aggregate", "listCollections", "listIndexes":
		if _, explain := lookup(cmd, "explain"); !explain {
			r, _, err := s.cursorResult(ctx, db, cmd, maxRows, f)
			return r, err
		}
	}
	raw, err := s.command(ctx, db, cmd)
	if err != nil {
		return nil, err
	}
	return vertical(raw, f), nil
}

// commandDoc reads runCommand's argument: a document or a command name.
func commandDoc(c call) (bson.D, error) {
	switch v := c.arg(0).(type) {
	case bson.D:
		return v, nil
	case string:
		return bson.D{{Key: v, Value: 1}}, nil
	}
	return nil, argErr(c, "takes a command document")
}

func (s *Session) runDatabase(ctx context.Context, st *statement, maxRows int, f formatter) (*model.ExecResult, error) {
	db := s.target(st)
	m := st.method
	if len(st.chain) > 0 {
		c := st.chain[0]
		if !(m.name == "aggregate" && (c.name == "toArray" || c.name == "pretty")) {
			return nil, &syntaxError{pos: c.pos, msg: fmt.Sprintf("%s cannot follow db.%s().", c.name, m.name)}
		}
	}
	switch m.name {
	case "runCommand", "adminCommand":
		cmd, err := commandDoc(m)
		if err != nil {
			return nil, err
		}
		if m.name == "adminCommand" {
			db = "admin"
		}
		return s.commandReply(ctx, db, cmd, maxRows, f)
	case "aggregate":
		pipeline, ok := m.arg(0).(bson.A)
		if !ok {
			return nil, argErr(m, "takes a pipeline")
		}
		cmd := bson.D{{Key: "aggregate", Value: 1}, {Key: "pipeline", Value: pipeline}}
		if opts, ok := m.arg(1).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		cmd = setKey(cmd, "cursor", bson.D{})
		r, _, err := s.cursorResult(ctx, db, cmd, maxRows, f)
		return r, err
	case "getCollectionNames":
		infos, err := s.collectionInfos(ctx, db, bson.D{})
		if err != nil {
			return nil, err
		}
		r := &model.ExecResult{Columns: []model.ColumnInfo{{Name: "name", TypeName: "string", Kind: model.KindText}}}
		for _, i := range infos {
			r.Rows = append(r.Rows, model.Row{model.Str(i.name)})
		}
		return r, nil
	case "getCollectionInfos":
		filter, err := docArg(m, 0, "filter")
		if err != nil {
			return nil, err
		}
		cmd := bson.D{{Key: "listCollections", Value: 1}, {Key: "filter", Value: filter}}
		if opts, ok := m.arg(1).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		r, _, err := s.cursorResult(ctx, db, cmd, maxRows, f)
		return r, err
	case "createCollection":
		name, ok := stringArg(m.args, 0)
		if !ok {
			return nil, argErr(m, "takes the name of the collection")
		}
		cmd := bson.D{{Key: "create", Value: name}}
		if opts, ok := m.arg(1).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		if _, err := s.command(ctx, db, cmd); err != nil {
			return nil, err
		}
		return okResult("Created collection " + name + ".")
	case "createView":
		name, ok1 := stringArg(m.args, 0)
		source, ok2 := stringArg(m.args, 1)
		pipeline, ok3 := m.arg(2).(bson.A)
		if !ok1 || !ok2 || !ok3 {
			return nil, argErr(m, "takes the view's name, its source collection and a pipeline")
		}
		cmd := bson.D{{Key: "create", Value: name}, {Key: "viewOn", Value: source}, {Key: "pipeline", Value: pipeline}}
		if opts, ok := m.arg(3).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		if _, err := s.command(ctx, db, cmd); err != nil {
			return nil, err
		}
		return okResult("Created view " + name + ".")
	case "dropDatabase":
		if _, err := s.command(ctx, db, bson.D{{Key: "dropDatabase", Value: 1}}); err != nil {
			return nil, err
		}
		return okResult("Dropped database " + db + ".")
	case "stats":
		cmd := bson.D{{Key: "dbStats", Value: 1}}
		if m.arg(0) != nil {
			if d, ok := m.arg(0).(bson.D); ok {
				cmd = append(cmd, d...)
			} else {
				cmd = append(cmd, bson.E{Key: "scale", Value: m.arg(0)})
			}
		}
		return s.commandReply(ctx, db, cmd, maxRows, f)
	case "serverStatus":
		return s.commandReply(ctx, "admin", bson.D{{Key: "serverStatus", Value: 1}}, maxRows, f)
	case "hostInfo":
		return s.commandReply(ctx, "admin", bson.D{{Key: "hostInfo", Value: 1}}, maxRows, f)
	case "serverBuildInfo":
		return s.commandReply(ctx, "admin", bson.D{{Key: "buildInfo", Value: 1}}, maxRows, f)
	case "hello", "isMaster":
		return s.commandReply(ctx, "admin", bson.D{{Key: "hello", Value: 1}}, maxRows, f)
	case "ping":
		return s.commandReply(ctx, db, bson.D{{Key: "ping", Value: 1}}, maxRows, f)
	case "version":
		raw, err := s.command(ctx, "admin", bson.D{{Key: "buildInfo", Value: 1}})
		if err != nil {
			return nil, err
		}
		v, _ := raw.Lookup("version").StringValueOK()
		return scalar("version", &v, model.KindText, "string"), nil
	case "getName":
		return scalar("name", model.Str(db), model.KindText, "string"), nil
	case "currentOp":
		pipeline := bson.A{bson.D{{Key: "$currentOp", Value: bson.D{{Key: "allUsers", Value: true}}}}}
		if filter, ok := m.arg(0).(bson.D); ok && len(filter) > 0 {
			pipeline = append(pipeline, bson.D{{Key: "$match", Value: filter}})
		}
		cmd := bson.D{{Key: "aggregate", Value: 1}, {Key: "pipeline", Value: pipeline}, {Key: "cursor", Value: bson.D{}}}
		r, _, err := s.cursorResult(ctx, "admin", cmd, maxRows, f)
		return r, err
	case "killOp":
		if m.arg(0) == nil {
			return nil, argErr(m, "takes the operation's opid")
		}
		return s.commandReply(ctx, "admin", bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: m.arg(0)}}, maxRows, f)
	case "getUsers", "getRoles":
		key, field := "usersInfo", "users"
		if m.name == "getRoles" {
			key, field = "rolesInfo", "roles"
		}
		cmd := bson.D{{Key: key, Value: 1}}
		if opts, ok := m.arg(0).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		raw, err := s.command(ctx, db, cmd)
		if err != nil {
			return nil, err
		}
		return arrayResult(raw, field, f)
	case "getUser", "getRole":
		name, ok := stringArg(m.args, 0)
		if !ok {
			return nil, argErr(m, "takes a name")
		}
		key, field := "usersInfo", "users"
		if m.name == "getRole" {
			key, field = "rolesInfo", "roles"
		}
		raw, err := s.command(ctx, db, bson.D{{Key: key, Value: name}})
		if err != nil {
			return nil, err
		}
		return arrayResult(raw, field, f)
	case "createUser":
		d, ok := m.arg(0).(bson.D)
		if !ok {
			return nil, argErr(m, "takes a user document")
		}
		user, _ := lookup(d, "user")
		name, _ := user.(string)
		cmd := bson.D{{Key: "createUser", Value: name}}
		for _, e := range d {
			if e.Key != "user" {
				cmd = append(cmd, e)
			}
		}
		if _, err := s.command(ctx, db, cmd); err != nil {
			return nil, err
		}
		return okResult("Created user " + name + ".")
	case "dropUser":
		name, ok := stringArg(m.args, 0)
		if !ok {
			return nil, argErr(m, "takes a user name")
		}
		if _, err := s.command(ctx, db, bson.D{{Key: "dropUser", Value: name}}); err != nil {
			return nil, err
		}
		return okResult("Dropped user " + name + ".")
	}
	return nil, &syntaxError{pos: m.pos, msg: fmt.Sprintf("db.%s() is not supported. Run the server command with db.runCommand({...}).", m.name)}
}

func okResult(notice string) (*model.ExecResult, error) {
	return &model.ExecResult{Notices: []string{notice}}, nil
}

// writeReply checks a write command's reply for write errors, which come
// with ok: 1.
func writeReply(raw bson.Raw) error {
	if errs, ok := raw.Lookup("writeErrors").ArrayOK(); ok {
		values, _ := errs.Values()
		if len(values) > 0 {
			doc, _ := values[0].DocumentOK()
			code, _ := doc.Lookup("code").AsInt64OK()
			msg, _ := doc.Lookup("errmsg").StringValueOK()
			e := serverErr(int32(code), "", msg)
			if len(values) > 1 {
				e.Detail = fmt.Sprintf("%d writes failed; this is the first.", len(values))
			}
			if idx, ok := doc.Lookup("index").AsInt64OK(); ok {
				e.Detail = strings.TrimSpace(e.Detail + fmt.Sprintf(" Document %d of the request.", idx+1))
			}
			if n, ok := raw.Lookup("n").AsInt64OK(); ok && n > 0 {
				e.Hint = fmt.Sprintf("%d writes before it succeeded.", n)
			}
			return e
		}
	}
	if wce, ok := raw.Lookup("writeConcernError").DocumentOK(); ok {
		code, _ := wce.Lookup("code").AsInt64OK()
		name, _ := wce.Lookup("codeName").StringValueOK()
		msg, _ := wce.Lookup("errmsg").StringValueOK()
		return serverErr(int32(code), name, msg)
	}
	return nil
}

func count(raw bson.Raw, key string) uint64 {
	n, _ := raw.Lookup(key).AsInt64OK()
	if n < 0 {
		return 0
	}
	return uint64(n)
}

func plural(n uint64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.FormatUint(n, 10) + " " + many
}

// isUpdateDoc reports whether u is an update with operators ($set...) or
// a pipeline, not a replacement.
func isUpdateDoc(u any) (bool, error) {
	switch v := u.(type) {
	case bson.A:
		return true, nil
	case bson.D:
		if len(v) == 0 {
			return false, nil
		}
		ops := strings.HasPrefix(v[0].Key, "$")
		for _, e := range v[1:] {
			if strings.HasPrefix(e.Key, "$") != ops {
				return false, fmt.Errorf("The update mixes operators ($set...) and plain fields.")
			}
		}
		return ops, nil
	}
	return false, fmt.Errorf("The update must be a document or a pipeline.")
}

func (s *Session) runCollection(ctx context.Context, st *statement, maxRows int, f formatter) (*model.ExecResult, error) {
	db := s.target(st)
	coll := st.coll
	m := st.method
	// db.orders.explain("executionStats").find(...)
	if m.name == "explain" && len(st.chain) > 0 {
		verbosity := "queryPlanner"
		if v, ok := stringArg(m.args, 0); ok {
			verbosity = v
		}
		inner := *st
		inner.method = st.chain[0]
		inner.chain = append(append([]call{}, st.chain[1:]...), call{name: "explain", args: []any{verbosity}})
		return s.runCollection(ctx, &inner, maxRows, f)
	}
	switch m.name {
	case "find", "findOne", "aggregate":
		return s.runQuery(ctx, st, db, maxRows, f)
	}
	explain := ""
	for _, c := range st.chain {
		switch c.name {
		case "explain":
			explain = "queryPlanner"
			if v, ok := stringArg(c.args, 0); ok {
				explain = v
			}
		case "toArray", "pretty":
		default:
			return nil, &syntaxError{pos: c.pos, msg: fmt.Sprintf("%s cannot follow %s().", c.name, m.name)}
		}
	}
	cmd, err := writeCommand(coll, m)
	if err != nil {
		return nil, err
	}
	if cmd != nil {
		if explain != "" {
			raw, err := s.command(ctx, db, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: explain}})
			if err != nil {
				return nil, err
			}
			return vertical(raw, f), nil
		}
		return s.runWrite(ctx, db, m, cmd, f)
	}
	if explain != "" && m.name != "countDocuments" && m.name != "count" && m.name != "distinct" {
		return nil, fmt.Errorf("%s() cannot be explained.", m.name)
	}

	switch m.name {
	case "countDocuments", "count":
		filter, err := docArg(m, 0, "filter")
		if err != nil {
			return nil, err
		}
		pipeline := bson.A{bson.D{{Key: "$match", Value: filter}}}
		cmd := bson.D{{Key: "aggregate", Value: coll}}
		if opts, ok := m.arg(1).(bson.D); ok {
			for _, e := range opts {
				switch e.Key {
				case "skip":
					pipeline = append(pipeline, bson.D{{Key: "$skip", Value: e.Value}})
				case "limit":
					pipeline = append(pipeline, bson.D{{Key: "$limit", Value: e.Value}})
				default:
					cmd = append(cmd, e)
				}
			}
		}
		pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: 1}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}})
		cmd = append(cmd, bson.E{Key: "pipeline", Value: pipeline}, bson.E{Key: "cursor", Value: bson.D{}})
		if explain != "" {
			raw, err := s.command(ctx, db, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: explain}})
			if err != nil {
				return nil, err
			}
			return vertical(raw, f), nil
		}
		return s.countResult(ctx, db, cmd)
	case "estimatedDocumentCount":
		raw, err := s.command(ctx, db, bson.D{{Key: "count", Value: coll}})
		if err != nil {
			return nil, err
		}
		n, _ := raw.Lookup("n").AsInt64OK()
		return scalar("count", model.Str(strconv.FormatInt(n, 10)), model.KindNumber, "long"), nil
	case "distinct":
		field, ok := stringArg(m.args, 0)
		if !ok {
			return nil, argErr(m, "takes a field name")
		}
		filter, err := docArg(m, 1, "filter")
		if err != nil {
			return nil, err
		}
		cmd := bson.D{{Key: "distinct", Value: coll}, {Key: "key", Value: field}, {Key: "query", Value: filter}}
		if opts, ok := m.arg(2).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		if explain != "" {
			raw, err := s.command(ctx, db, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: explain}})
			if err != nil {
				return nil, err
			}
			return vertical(raw, f), nil
		}
		raw, err := s.command(ctx, db, cmd)
		if err != nil {
			return nil, err
		}
		return valuesResult(field, raw.Lookup("values"), maxRows, f), nil
	case "getIndexes", "getIndexSpecs", "indexes":
		r, _, err := s.cursorResult(ctx, db, bson.D{{Key: "listIndexes", Value: coll}}, 0, f)
		return r, err
	case "createIndex", "ensureIndex", "createIndexes":
		return s.createIndexes(ctx, db, coll, m)
	case "dropIndex", "dropIndexes":
		index := any("*")
		if m.arg(0) != nil {
			index = m.arg(0)
		} else if m.name == "dropIndex" {
			return nil, argErr(m, "takes an index name or key")
		}
		if _, err := s.command(ctx, db, bson.D{{Key: "dropIndexes", Value: coll}, {Key: "index", Value: index}}); err != nil {
			return nil, err
		}
		if index == "*" {
			return okResult("Dropped the indexes of " + coll + " (all but _id).")
		}
		return okResult("Dropped index " + literalOrName(index) + ".")
	case "drop":
		_, err := s.command(ctx, db, bson.D{{Key: "drop", Value: coll}})
		if err != nil {
			if ce, ok := err.(mongo.CommandError); ok && ce.Code == 26 {
				return okResult("Collection " + coll + " does not exist.")
			}
			return nil, err
		}
		delete(s.views, [2]string{db, coll})
		return okResult("Dropped collection " + coll + ".")
	case "renameCollection":
		to, ok := stringArg(m.args, 0)
		if !ok {
			return nil, argErr(m, "takes the new name")
		}
		cmd := bson.D{{Key: "renameCollection", Value: db + "." + coll}, {Key: "to", Value: db + "." + to}}
		if b, ok := m.arg(1).(bool); ok {
			cmd = append(cmd, bson.E{Key: "dropTarget", Value: b})
		}
		if _, err := s.command(ctx, "admin", cmd); err != nil {
			return nil, err
		}
		return okResult("Renamed " + coll + " to " + to + ".")
	case "stats":
		cmd := bson.D{{Key: "aggregate", Value: coll}, {Key: "pipeline", Value: bson.A{
			bson.D{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}, {Key: "count", Value: bson.D{}}}}},
		}}, {Key: "cursor", Value: bson.D{}}}
		cur, err := s.client.Database(db).RunCommandCursor(ctx, cmd)
		if err != nil {
			return nil, err
		}
		defer cur.Close(context.WithoutCancel(ctx))
		if cur.Next(ctx) {
			return vertical(cur.Current, f), nil
		}
		if err := cur.Err(); err != nil {
			return nil, err
		}
		return okResult("No statistics.")
	case "validate":
		cmd := bson.D{{Key: "validate", Value: coll}}
		switch v := m.arg(0).(type) {
		case bool:
			cmd = append(cmd, bson.E{Key: "full", Value: v})
		case bson.D:
			cmd = append(cmd, v...)
		}
		return s.commandReply(ctx, db, cmd, maxRows, f)
	case "getName":
		return scalar("name", model.Str(coll), model.KindText, "string"), nil
	case "getFullName":
		return scalar("name", model.Str(db+"."+coll), model.KindText, "string"), nil
	case "watch", "mapReduce":
		return nil, &syntaxError{pos: m.pos, msg: fmt.Sprintf("%s is not supported in the editor.", m.name)}
	}
	return nil, &syntaxError{pos: m.pos, msg: fmt.Sprintf("Unknown collection method %s.", m.name)}
}

func literalOrName(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return literal(v)
}

func (s *Session) countResult(ctx context.Context, db string, cmd bson.D) (*model.ExecResult, error) {
	cur, err := s.client.Database(db).RunCommandCursor(ctx, cmd)
	if err != nil {
		return nil, err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	var n int64
	if cur.Next(ctx) {
		n, _ = cur.Current.Lookup("n").AsInt64OK()
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	return scalar("count", model.Str(strconv.FormatInt(n, 10)), model.KindNumber, "long"), nil
}

// valuesResult shows the values of an array (distinct) in one column.
func valuesResult(name string, arr bson.RawValue, maxRows int, f formatter) *model.ExecResult {
	t := newTable()
	t.column(name)
	r := &model.ExecResult{}
	if a, ok := arr.ArrayOK(); ok {
		values, _ := a.Values()
		for _, v := range values {
			if maxRows > 0 && len(t.rows) >= maxRows {
				r.Truncated = true
				break
			}
			t.rows = append(t.rows, []bson.RawValue{v})
			if v.Type != bson.TypeNull && !containsType(t.types[0], v.Type) {
				t.types[0] = append(t.types[0], v.Type)
			}
		}
	}
	r.Columns = t.columns()
	r.Rows = t.cells(f)
	return r
}

func (s *Session) createIndexes(ctx context.Context, db, coll string, m call) (*model.ExecResult, error) {
	var keys []bson.D
	switch m.name {
	case "createIndexes":
		arr, ok := m.arg(0).(bson.A)
		if !ok {
			return nil, argErr(m, "takes an array of index keys")
		}
		for _, k := range arr {
			d, ok := k.(bson.D)
			if !ok {
				return nil, argErr(m, "takes an array of index keys")
			}
			keys = append(keys, d)
		}
	default:
		d, ok := m.arg(0).(bson.D)
		if !ok || len(d) == 0 {
			return nil, argErr(m, "takes the index keys, such as {name: 1}")
		}
		keys = []bson.D{d}
	}
	opts, _ := m.arg(1).(bson.D)
	if m.arg(1) != nil && opts == nil {
		return nil, argErr(m, "takes index options as a document")
	}
	var indexes bson.A
	var names []string
	for _, k := range keys {
		spec := bson.D{{Key: "key", Value: k}}
		name, _ := lookup(opts, "name")
		n, _ := name.(string)
		if n == "" || len(keys) > 1 {
			n = indexName(k)
		}
		spec = append(spec, bson.E{Key: "name", Value: n})
		for _, e := range opts {
			if e.Key != "name" {
				spec = append(spec, e)
			}
		}
		names = append(names, n)
		indexes = append(indexes, spec)
	}
	raw, err := s.command(ctx, db, bson.D{{Key: "createIndexes", Value: coll}, {Key: "indexes", Value: indexes}})
	if err != nil {
		return nil, err
	}
	r := &model.ExecResult{Columns: []model.ColumnInfo{{Name: "name", TypeName: "string", Kind: model.KindText}}}
	for _, n := range names {
		r.Rows = append(r.Rows, model.Row{model.Str(n)})
	}
	if note, ok := raw.Lookup("note").StringValueOK(); ok {
		r.Notices = append(r.Notices, note)
	}
	return r, nil
}

// indexName is the default name of an index: field_direction joined by
// underscores, as the server and drivers name it.
func indexName(keys bson.D) string {
	parts := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		var dir string
		switch v := k.Value.(type) {
		case string:
			dir = v
		case float64:
			dir = strconv.FormatFloat(v, 'f', -1, 64)
		default:
			dir = fmt.Sprint(v)
		}
		parts = append(parts, k.Key, dir)
	}
	return strings.Join(parts, "_")
}

// writeCommand builds the command of a write method; nil when m is not
// one.
func writeCommand(coll string, m call) (bson.D, error) {
	switch m.name {
	case "insertOne", "insertMany", "insert":
		var docs bson.A
		switch v := m.arg(0).(type) {
		case bson.D:
			if m.name == "insertMany" {
				return nil, argErr(m, "takes an array of documents")
			}
			docs = bson.A{v}
		case bson.A:
			if m.name == "insertOne" {
				return nil, argErr(m, "takes one document")
			}
			docs = v
		default:
			return nil, argErr(m, "takes a document")
		}
		for i, d := range docs {
			doc, ok := d.(bson.D)
			if !ok {
				return nil, fmt.Errorf("Item %d of the array is not a document.", i+1)
			}
			// Like the drivers, give the document an _id here so the result
			// can show it.
			if !hasKey(doc, "_id") {
				docs[i] = append(bson.D{{Key: "_id", Value: bson.NewObjectID()}}, doc...)
			}
		}
		cmd := bson.D{{Key: "insert", Value: coll}, {Key: "documents", Value: docs}}
		if opts, ok := m.arg(1).(bson.D); ok {
			cmd = append(cmd, opts...)
		}
		return cmd, nil
	case "updateOne", "updateMany", "replaceOne", "update":
		filter, err := docArg(m, 0, "filter")
		if err != nil {
			return nil, err
		}
		u := m.arg(1)
		ops, err := isUpdateDoc(u)
		if err != nil {
			return nil, err
		}
		switch {
		case m.name == "replaceOne" && ops:
			return nil, fmt.Errorf("replaceOne takes a whole document, without operators such as $set.")
		case (m.name == "updateOne" || m.name == "updateMany") && !ops:
			return nil, fmt.Errorf("%s takes update operators such as {$set: {...}} or a pipeline; use replaceOne to replace the document.", m.name)
		}
		stmt := bson.D{{Key: "q", Value: filter}, {Key: "u", Value: u}, {Key: "multi", Value: m.name == "updateMany"}}
		top := bson.D{}
		if opts, ok := m.arg(2).(bson.D); ok {
			for _, e := range opts {
				switch e.Key {
				case "upsert", "arrayFilters", "hint", "collation", "multi", "sort":
					stmt = setKey(stmt, e.Key, e.Value)
				default:
					top = append(top, e)
				}
			}
		}
		cmd := bson.D{{Key: "update", Value: coll}, {Key: "updates", Value: bson.A{stmt}}}
		return append(cmd, top...), nil
	case "deleteOne", "deleteMany", "remove":
		filter, err := docArg(m, 0, "filter")
		if err != nil {
			return nil, err
		}
		limit := 0
		if m.name == "deleteOne" {
			limit = 1
		}
		stmt := bson.D{{Key: "q", Value: filter}}
		top := bson.D{}
		switch v := m.arg(1).(type) {
		case bool:
			if v {
				limit = 1
			}
		case bson.D:
			for _, e := range v {
				switch e.Key {
				case "justOne":
					if b, _ := e.Value.(bool); b {
						limit = 1
					}
				case "hint", "collation":
					stmt = append(stmt, e)
				default:
					top = append(top, e)
				}
			}
		}
		stmt = append(stmt, bson.E{Key: "limit", Value: limit})
		cmd := bson.D{{Key: "delete", Value: coll}, {Key: "deletes", Value: bson.A{stmt}}}
		return append(cmd, top...), nil
	case "findOneAndUpdate", "findOneAndReplace", "findOneAndDelete", "findAndModify":
		var filter bson.D
		var err error
		cmd := bson.D{{Key: "findAndModify", Value: coll}}
		optsAt := 2
		if m.name == "findAndModify" {
			d, ok := m.arg(0).(bson.D)
			if !ok {
				return nil, argErr(m, "takes a document")
			}
			return append(cmd, d...), nil
		}
		if filter, err = docArg(m, 0, "filter"); err != nil {
			return nil, err
		}
		cmd = append(cmd, bson.E{Key: "query", Value: filter})
		switch m.name {
		case "findOneAndDelete":
			cmd = append(cmd, bson.E{Key: "remove", Value: true})
			optsAt = 1
		default:
			u := m.arg(1)
			ops, err := isUpdateDoc(u)
			if err != nil {
				return nil, err
			}
			if m.name == "findOneAndReplace" && ops {
				return nil, fmt.Errorf("findOneAndReplace takes a whole document, without operators such as $set.")
			}
			if m.name == "findOneAndUpdate" && !ops {
				return nil, fmt.Errorf("findOneAndUpdate takes update operators such as {$set: {...}} or a pipeline.")
			}
			cmd = append(cmd, bson.E{Key: "update", Value: u})
		}
		if opts, ok := m.arg(optsAt).(bson.D); ok {
			for _, e := range opts {
				switch e.Key {
				case "returnDocument":
					cmd = setKey(cmd, "new", e.Value == "after")
				case "returnNewDocument":
					cmd = setKey(cmd, "new", e.Value)
				case "projection":
					cmd = setKey(cmd, "fields", e.Value)
				default:
					cmd = setKey(cmd, e.Key, e.Value)
				}
			}
		}
		return cmd, nil
	case "bulkWrite":
		return nil, &syntaxError{pos: m.pos, msg: "bulkWrite is not supported yet; run insertMany, updateMany or deleteMany instead."}
	}
	return nil, nil
}

// runWrite sends a write command and reports what it changed.
func (s *Session) runWrite(ctx context.Context, db string, m call, cmd bson.D, f formatter) (*model.ExecResult, error) {
	raw, err := s.command(ctx, db, cmd)
	if err != nil {
		return nil, err
	}
	if err := writeReply(raw); err != nil {
		return nil, err
	}
	r := &model.ExecResult{}
	switch cmd[0].Key {
	case "insert":
		n := count(raw, "n")
		r.RowsAffected = &n
		r.Notices = []string{"Inserted " + plural(n, "document", "documents") + "."}
		docs, _ := lookup(cmd, "documents")
		t := newTable()
		for i, d := range docs.(bson.A) {
			if uint64(i) >= n {
				break
			}
			id, _ := lookup(d.(bson.D), "_id")
			raw, err := bson.Marshal(bson.D{{Key: "insertedId", Value: id}})
			if err == nil {
				_ = t.add(raw)
			}
		}
		res := t.result(f)
		r.Columns, r.Rows = res.Columns, res.Rows
	case "update":
		matched, modified := count(raw, "n"), count(raw, "nModified")
		upserted, _ := raw.Lookup("upserted").ArrayOK()
		values, _ := upserted.Values()
		matched -= uint64(len(values))
		affected := modified + uint64(len(values))
		r.RowsAffected = &affected
		r.Notices = []string{fmt.Sprintf("Matched %s, modified %d.", plural(matched, "document", "documents"), modified)}
		if len(values) > 0 {
			t := newTable()
			for _, v := range values {
				if d, ok := v.DocumentOK(); ok {
					id := d.Lookup("_id")
					raw, err := bson.Marshal(bson.D{{Key: "upsertedId", Value: id}})
					if err == nil {
						_ = t.add(raw)
					}
				}
			}
			res := t.result(f)
			r.Columns, r.Rows = res.Columns, res.Rows
			r.Notices = append(r.Notices, "Inserted "+plural(uint64(len(values)), "document", "documents")+" (upsert).")
		}
	case "delete":
		n := count(raw, "n")
		r.RowsAffected = &n
		r.Notices = []string{"Deleted " + plural(n, "document", "documents") + "."}
	case "findAndModify":
		t := newTable()
		if doc, ok := raw.Lookup("value").DocumentOK(); ok {
			if err := t.add(doc); err != nil {
				return nil, err
			}
		}
		res := t.result(f)
		r.Columns, r.Rows = res.Columns, res.Rows
		n := count(raw.Lookup("lastErrorObject").Document(), "n")
		r.RowsAffected = &n
		if len(t.rows) == 0 {
			r.Notices = []string{"No document matched."}
		}
	}
	return r, nil
}

// runQuery runs find, findOne and aggregate.
func (s *Session) runQuery(ctx context.Context, st *statement, db string, maxRows int, f formatter) (*model.ExecResult, error) {
	q, err := buildQuery(st, maxRows)
	if err != nil {
		return nil, err
	}
	if q.explain != "" {
		raw, err := s.command(ctx, db, bson.D{{Key: "explain", Value: q.command}, {Key: "verbosity", Value: q.explain}})
		if err != nil {
			return nil, err
		}
		return vertical(raw, f), nil
	}
	if q.count {
		stages := q.stages()
		stages = append(stages, bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: 1}, {Key: "n", Value: bson.D{{Key: "$sum", Value: 1}}}}}})
		return s.countResult(ctx, db, bson.D{{Key: "aggregate", Value: st.coll}, {Key: "pipeline", Value: stages}, {Key: "cursor", Value: bson.D{}}})
	}
	r, t, err := s.cursorResult(ctx, db, q.command, 0, f)
	if err != nil {
		return nil, err
	}
	if maxRows > 0 && len(r.Rows) > maxRows {
		r.Rows = r.Rows[:maxRows]
		t.rows = t.rows[:maxRows]
		r.Truncated = q.userLimit == 0 || q.userLimit > int64(maxRows)
	}
	if q.method == "aggregate" {
		if writesOut(q.pipeline) {
			r.Notices = append(r.Notices, "The pipeline wrote its result to a collection.")
		}
		r.ReadOnlyReason = model.Str("Only the documents of a find can be edited.")
		return r, nil
	}
	target, reason := s.editable(ctx, db, st.coll, q, t)
	if target != nil {
		r.Editable = target
	} else {
		r.ReadOnlyReason = &reason
	}
	return r, nil
}
