package mongodb

// Grid edits and the DDL of collections and views.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

// editable says whether the documents of a find can be edited: a
// collection (not a view or a system collection), a projection that only
// picks top-level fields, and _id in the result. An empty reason comes with
// a target.
func (s *Session) editable(ctx context.Context, db, coll string, q *query, t *table) (*model.EditTarget, string) {
	if strings.HasPrefix(coll, "system.") || db == "config" || db == "local" {
		return nil, "System collections are read-only."
	}
	if q.projection != nil {
		proj, ok := q.projection.(bson.D)
		if !ok {
			return nil, "The projection is not a document."
		}
		for _, e := range proj {
			if strings.Contains(e.Key, ".") || strings.HasPrefix(e.Key, "$") || !isFlag(e.Value) {
				return nil, "The projection computes or reshapes fields, so they cannot be saved back."
			}
		}
	}
	if hasKey(bsonD(q.command), "returnKey") || hasKey(bsonD(q.command), "showRecordId") {
		return nil, "returnKey and showRecordId results cannot be edited."
	}
	view, err := s.isView(ctx, db, coll)
	if err != nil {
		return nil, "The collection could not be checked."
	}
	if view {
		return nil, "Views cannot be edited."
	}
	id, ok := t.index["_id"]
	if !ok {
		return nil, "The result must include _id to edit documents."
	}
	columns := make([]*model.EditColumn, len(t.names))
	for i, name := range t.names {
		if strings.Contains(name, ".") || strings.HasPrefix(name, "$") {
			continue
		}
		columns[i] = &model.EditColumn{Name: name, TypeName: t.typeName(i)}
	}
	database := db
	return &model.EditTarget{Schema: &database, Table: coll, Columns: columns, Key: []int{id}}, ""
}

func bsonD(v any) bson.D {
	d, _ := v.(bson.D)
	return d
}

// isFlag reports whether a projection value includes or excludes a field
// (1, 0, true, false).
func isFlag(v any) bool {
	switch x := v.(type) {
	case bool:
		return true
	case int32:
		return x == 0 || x == 1
	case int64:
		return x == 0 || x == 1
	case float64:
		return x == 0 || x == 1
	}
	return false
}

func (s *Session) isView(ctx context.Context, db, coll string) (bool, error) {
	if v, ok := s.views[[2]string{db, coll}]; ok {
		return v, nil
	}
	infos, err := s.collectionInfos(ctx, db, bson.D{{Key: "name", Value: coll}})
	if err != nil {
		return false, err
	}
	view := len(infos) == 1 && infos[0].kind == "view"
	s.views[[2]string{db, coll}] = view
	return view, nil
}

// cellValue turns the grid's text back into a BSON value. The column's type
// decides how bare text reads: a string column keeps the text as it is, a
// number, date or ObjectId column reads it as one; otherwise the text is a
// shell literal ({...}, [...], ObjectId("..."), "text", 12), and text that
// is not one is a string where the column holds strings.
func cellValue(text *string, typ string) (any, error) {
	if text == nil {
		return nil, nil
	}
	v := *text
	trimmed := strings.TrimSpace(v)
	types := strings.Split(typ, "|")
	if len(types) == 1 {
		switch types[0] {
		case "string", "symbol":
			return v, nil
		case "int":
			if n, err := strconv.ParseInt(trimmed, 10, 32); err == nil {
				return int32(n), nil
			}
		case "long":
			if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
				return n, nil
			}
		case "double":
			switch trimmed {
			case "NaN":
				return math.NaN(), nil
			case "Infinity":
				return math.Inf(1), nil
			case "-Infinity":
				return math.Inf(-1), nil
			}
			if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
				return f, nil
			}
		case "decimal":
			if d, err := bson.ParseDecimal128(trimmed); err == nil {
				return d, nil
			}
		case "bool":
			switch trimmed {
			case "true":
				return true, nil
			case "false":
				return false, nil
			}
		case "date":
			if t, err := parseDate(trimmed); err == nil {
				return bson.NewDateTimeFromTime(t), nil
			}
		case "objectId":
			if id, err := bson.ObjectIDFromHex(trimmed); err == nil {
				return id, nil
			}
		}
	}
	val, err := parseValue(v)
	if err != nil {
		for _, t := range types {
			if t == "string" || t == "null" {
				return v, nil
			}
		}
		return nil, apperr.Invalidf("%q is not a valid value: %v Write strings in quotes.", v, err)
	}
	return val, nil
}

// ApplyChanges saves the grid's changes. On a replica set or sharded
// cluster they run in one transaction; a standalone server has no
// transactions, so the writes run one by one and a failure leaves the
// earlier ones saved (the error says how many).
func (s *Session) ApplyChanges(ctx context.Context, req model.ApplyRequest) (*model.ApplyResult, error) {
	ops, result, err := planChanges(&req.Target, req.Changes)
	if err != nil {
		return nil, err
	}
	if len(ops) == 0 {
		return result, nil
	}
	db := s.database()
	if req.Target.Schema != nil {
		db = *req.Target.Schema
	}
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	started := time.Now()
	err = s.applyInTransaction(opCtx, db, ops)
	if errors.Is(err, errNoTransactions) {
		var done int
		done, err = s.applyOps(opCtx, db, ops)
		if err != nil && done > 0 {
			e := *apperr.From(fail(opCtx, err))
			e.Detail = strings.TrimSpace(e.Detail + fmt.Sprintf(" The server has no transactions (standalone), so the first %s stayed saved.", plural(uint64(done), "change", "changes")))
			return nil, &e
		}
	}
	if err != nil {
		return nil, fail(opCtx, err)
	}
	result.ElapsedMs = uint64(time.Since(started).Milliseconds())
	return result, nil
}

var errNoTransactions = errors.New("no transactions")

// writeOp is one command of a save; check verifies its reply.
type writeOp struct {
	cmd bson.D
	// The key must match exactly one document.
	mustMatch bool
}

func (s *Session) applyInTransaction(ctx context.Context, db string, ops []writeOp) error {
	sess, err := s.client.StartSession()
	if err != nil {
		return errNoTransactions
	}
	defer sess.EndSession(context.WithoutCancel(ctx))
	if err := sess.StartTransaction(); err != nil {
		return errNoTransactions
	}
	sctx := mongo.NewSessionContext(ctx, sess)
	for i, op := range ops {
		if err := s.applyOp(sctx, db, op); err != nil {
			_ = sess.AbortTransaction(context.WithoutCancel(ctx))
			if i == 0 && noTransactionSupport(err) {
				return errNoTransactions
			}
			return err
		}
	}
	return sess.CommitTransaction(ctx)
}

// noTransactionSupport reports the error a standalone server gives a
// transaction.
func noTransactionSupport(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Code == 20 {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "Transaction numbers are only allowed") || strings.Contains(msg, "does not support transactions")
}

func (s *Session) applyOps(ctx context.Context, db string, ops []writeOp) (int, error) {
	for i, op := range ops {
		if err := s.applyOp(ctx, db, op); err != nil {
			return i, err
		}
	}
	return len(ops), nil
}

func (s *Session) applyOp(ctx context.Context, db string, op writeOp) error {
	raw, err := s.client.Database(db).RunCommand(ctx, op.cmd).Raw()
	if err != nil {
		return err
	}
	if err := writeReply(raw); err != nil {
		return err
	}
	if op.mustMatch && count(raw, "n") != 1 {
		return apperr.New(apperr.Database, "A document's _id no longer matches exactly one document; nothing was saved.")
	}
	return nil
}

func planChanges(target *model.EditTarget, changes []model.RowChange) ([]writeOp, *model.ApplyResult, error) {
	coll := target.Table
	if len(target.Key) != 1 {
		return nil, nil, apperr.New(apperr.Invalid, "Documents are matched by _id.")
	}
	keyCol := target.Columns[target.Key[0]]
	if keyCol == nil {
		return nil, nil, apperr.New(apperr.Invalid, "Documents are matched by _id.")
	}
	column := func(i int) (*model.EditColumn, error) {
		if i < 0 || i >= len(target.Columns) || target.Columns[i] == nil {
			return nil, apperr.Invalidf("Column %d cannot be edited.", i+1)
		}
		return target.Columns[i], nil
	}
	result := &model.ApplyResult{}
	var ops []writeOp
	for _, ch := range changes {
		var id any
		if ch.Op != model.OpInsert {
			if len(ch.Key) != 1 || ch.Key[0] == nil {
				return nil, nil, apperr.New(apperr.Invalid, "A changed document has no _id.")
			}
			v, err := cellValue(ch.Key[0], keyCol.TypeName)
			if err != nil {
				return nil, nil, err
			}
			id = v
		}
		switch ch.Op {
		case model.OpUpdate:
			set := bson.D{}
			for _, cv := range ch.Values {
				c, err := column(cv.Column)
				if err != nil {
					return nil, nil, err
				}
				v, err := cellValue(cv.Value, c.TypeName)
				if err != nil {
					return nil, nil, err
				}
				set = append(set, bson.E{Key: c.Name, Value: v})
			}
			if len(set) == 0 {
				continue
			}
			stmt := bson.D{{Key: "q", Value: bson.D{{Key: "_id", Value: id}}}, {Key: "u", Value: bson.D{{Key: "$set", Value: set}}}}
			ops = append(ops, writeOp{cmd: bson.D{{Key: "update", Value: coll}, {Key: "updates", Value: bson.A{stmt}}}, mustMatch: true})
			result.Updated++
		case model.OpDelete:
			stmt := bson.D{{Key: "q", Value: bson.D{{Key: "_id", Value: id}}}, {Key: "limit", Value: 1}}
			ops = append(ops, writeOp{cmd: bson.D{{Key: "delete", Value: coll}, {Key: "deletes", Value: bson.A{stmt}}}, mustMatch: true})
			result.Deleted++
		case model.OpInsert:
			doc := bson.D{}
			for _, cv := range ch.Values {
				if cv.Value == nil {
					continue
				}
				c, err := column(cv.Column)
				if err != nil {
					return nil, nil, err
				}
				v, err := cellValue(cv.Value, c.TypeName)
				if err != nil {
					return nil, nil, err
				}
				doc = append(doc, bson.E{Key: c.Name, Value: v})
			}
			if !hasKey(doc, "_id") {
				doc = append(bson.D{{Key: "_id", Value: bson.NewObjectID()}}, doc...)
			}
			ops = append(ops, writeOp{cmd: bson.D{{Key: "insert", Value: coll}, {Key: "documents", Value: bson.A{doc}}}})
			result.Inserted++
		default:
			return nil, nil, apperr.Invalidf("Unknown change %q.", ch.Op)
		}
	}
	return ops, result, nil
}

// ObjectDDL writes the commands that create a collection (with its options
// and indexes) or a view.
func (s *Session) ObjectDDL(ctx context.Context, schema, name, kind string) (string, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	infos, err := s.collectionInfos(opCtx, schema, bson.D{{Key: "name", Value: name}})
	if err != nil {
		return "", fail(opCtx, err)
	}
	if len(infos) == 0 {
		return "", apperr.NotFoundf("%s.%s was not found.", schema, name)
	}
	info := infos[0]
	f := formatter{}
	lines := []string{"use " + schema}
	opts, _ := info.options.Elements()
	if info.kind == "view" {
		var source, pipeline string
		rest := []string{}
		for _, e := range opts {
			switch e.Key() {
			case "viewOn":
				source = f.text(e.Value())
			case "pipeline":
				pipeline = f.text(e.Value())
			default:
				rest = append(rest, quoted(e.Key())+": "+f.text(e.Value()))
			}
		}
		if pipeline == "" {
			pipeline = "[]"
		}
		line := "db.createView(" + quoted(name) + ", " + source + ", " + pipeline
		if len(rest) > 0 {
			line += ", {" + strings.Join(rest, ", ") + "}"
		}
		return strings.Join(append(lines, line+")"), "\n") + "\n", nil
	}
	var parts []string
	for _, e := range opts {
		parts = append(parts, quoted(e.Key())+": "+f.text(e.Value()))
	}
	line := "db.createCollection(" + quoted(name)
	if len(parts) > 0 {
		line += ", {" + strings.Join(parts, ", ") + "}"
	}
	lines = append(lines, line+")")
	cur, err := s.client.Database(schema).RunCommandCursor(opCtx, bson.D{{Key: "listIndexes", Value: name}})
	if err != nil {
		return "", fail(opCtx, err)
	}
	defer cur.Close(context.WithoutCancel(opCtx))
	ref := collectionRef(name)
	for cur.Next(opCtx) {
		elems, _ := cur.Current.Elements()
		var key string
		var rest []string
		for _, e := range elems {
			switch e.Key() {
			case "v", "ns":
			case "key":
				key = f.text(e.Value())
			default:
				rest = append(rest, quoted(e.Key())+": "+f.text(e.Value()))
			}
		}
		if n, _ := cur.Current.Lookup("name").StringValueOK(); n == "_id_" {
			continue
		}
		lines = append(lines, ref+".createIndex("+key+", {"+strings.Join(rest, ", ")+"})")
	}
	if err := cur.Err(); err != nil {
		return "", fail(opCtx, err)
	}
	return strings.Join(lines, "\n") + "\n", nil
}
