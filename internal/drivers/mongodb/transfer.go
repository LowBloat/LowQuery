package mongodb

// What export and import need from a MongoDB session: documents as they
// are, not as rows.

import (
	"context"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// EachDocument reads every document of a collection or view, in natural
// order, until fn fails.
func (s *Session) EachDocument(ctx context.Context, db, coll string, fn func(bson.Raw) error) (uint64, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	cur, err := s.client.Database(db).RunCommandCursor(opCtx, bson.D{{Key: "find", Value: coll}, {Key: "filter", Value: bson.D{}}})
	if err != nil {
		return 0, fail(opCtx, err)
	}
	defer cur.Close(context.WithoutCancel(opCtx))
	var n uint64
	for cur.Next(opCtx) {
		if err := fn(cur.Current); err != nil {
			return n, err
		}
		n++
	}
	if err := cur.Err(); err != nil {
		return n, fail(opCtx, err)
	}
	return n, nil
}

// InsertDocuments inserts docs in order; the first failure stops it and
// leaves the documents before it inserted.
func (s *Session) InsertDocuments(ctx context.Context, db, coll string, docs []bson.D) error {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	arr := make(bson.A, len(docs))
	for i, d := range docs {
		arr[i] = d
	}
	raw, err := s.command(opCtx, db, bson.D{{Key: "insert", Value: coll}, {Key: "documents", Value: arr}, {Key: "ordered", Value: true}})
	if err != nil {
		return fail(opCtx, err)
	}
	return writeReply(raw)
}

// DeleteAll deletes every document of a collection, keeping the
// collection, its options and indexes.
func (s *Session) DeleteAll(ctx context.Context, db, coll string) error {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	raw, err := s.command(opCtx, db, bson.D{{Key: "delete", Value: coll}, {Key: "deletes", Value: bson.A{
		bson.D{{Key: "q", Value: bson.D{}}, {Key: "limit", Value: 0}},
	}}})
	if err != nil {
		return fail(opCtx, err)
	}
	return writeReply(raw)
}

// ShellDocument is a document as a mongosh literal, binary data in full.
func ShellDocument(raw bson.Raw) string {
	return formatter{}.text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: raw})
}

// JSONDocument is a document as Extended JSON: relaxed (plain numbers
// and ISO dates, as mongoexport writes), except that longs keep their type
// ({"$numberLong": "..."}) and doubles their point, so an import gives back
// the same types.
func JSONDocument(raw bson.Raw) string {
	return formatter{json: true}.text(bson.RawValue{Type: bson.TypeEmbeddedDocument, Value: raw})
}

// FindAll is the command that reads a whole collection of any database.
func FindAll(db, coll string) string {
	return "db.getSiblingDB(" + quoted(db) + ").getCollection(" + quoted(coll) + ").find({})"
}

// CollectionRef is how a script names a collection: db.orders or
// db.getCollection("...").
func CollectionRef(coll string) string { return collectionRef(coll) }

// ParseDocuments reads documents from a file: a JSON array of them, or one
// after another (one per line, as mongoexport writes them). Extended JSON
// and mongosh literals are both understood.
func ParseDocuments(text string) ([]bson.D, error) {
	l := &lexer{src: strings.TrimPrefix(text, "\uFEFF")}
	l.skip()
	lineOf := func(pos int) int { return strings.Count(l.src[:min(pos, len(l.src))], "\n") + 1 }
	wrap := func(err error) error {
		if se, ok := err.(*syntaxError); ok {
			return apperr.Invalidf("Line %d of the file: %s", lineOf(se.pos), se.msg)
		}
		return err
	}
	var values []any
	if l.peek() == '[' {
		v, err := l.value()
		if err != nil {
			return nil, wrap(err)
		}
		values = v.(bson.A)
		l.skip()
		if !l.eof() {
			return nil, wrap(l.fail("Unexpected text after the array."))
		}
	} else {
		for {
			l.skip()
			if l.eof() {
				break
			}
			v, err := l.value()
			if err != nil {
				return nil, wrap(err)
			}
			values = append(values, v)
			l.accept(',')
		}
	}
	docs := make([]bson.D, len(values))
	for i, v := range values {
		d, ok := v.(bson.D)
		if !ok {
			return nil, apperr.Invalidf("Item %d of the file is not a document.", i+1)
		}
		docs[i] = d
	}
	if len(docs) == 0 {
		return nil, apperr.New(apperr.Invalid, "The file has no documents.")
	}
	return docs, nil
}
