package transfer

// MongoDB has documents, not rows. An export writes a mongosh script
// (createCollection, createIndex and insertMany commands that run back in
// LowQuery or mongosh), the documents as Extended JSON (as mongoexport
// does), or CSV with a column per top-level field. An import inserts the
// documents of a JSON file as they are, or the rows of a CSV file as
// documents with the types the values suggest. There are no transactions:
// a failed import leaves the batches already inserted.

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/model"
	"github.com/LowBloat/LowQuery/internal/textcodec"
)

const (
	// documentsPerInsert is the size of an insertMany in a script.
	documentsPerInsert = 100
	// importBatch is the number of documents per insert of an import.
	importBatch = 500
)

func scriptComment(text string) string {
	var b strings.Builder
	for _, l := range rustLines(text) {
		b.WriteString("// ")
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func exportMongo(ctx context.Context, s *mongodb.Session, req ExportRequest, objects []model.DbObject, progress progressFunc) (*ExportSummary, error) {
	var collections, views []string
	for _, o := range objects {
		switch o.Kind {
		case "collection":
			collections = append(collections, o.Name)
		case "view":
			views = append(views, o.Name)
		}
	}
	if req.Format == FormatSQL {
		out, err := createOutput(req.Path)
		if err != nil {
			return nil, err
		}
		summary, err := writeMongoScript(ctx, s, req, collections, views, progress, out)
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
	// A database export dumps the collections; picking a view exports its
	// documents.
	data := collections
	if req.Objects != nil {
		data = append(append([]string{}, collections...), views...)
	}
	if len(data) == 0 {
		return nil, apperr.New(apperr.Invalid, "There are no collections to export.")
	}
	if req.Format != FormatJSON {
		return exportRows(ctx, s, req, data, progress)
	}
	single := len(data) == 1 && req.Objects != nil
	if !single {
		if err := os.MkdirAll(req.Path, 0o755); err != nil {
			return nil, ioError(err)
		}
	}
	summary := newExportSummary()
	for i, coll := range data {
		path := req.Path
		if !single {
			path = joinPath(req.Path, fileName(coll, "json"))
		}
		out, err := createOutput(path)
		if err != nil {
			return nil, err
		}
		out.print("[")
		first := true
		n, err := s.EachDocument(ctx, req.Schema, coll, func(raw bson.Raw) error {
			text := mongodb.JSONDocument(raw)
			if !first {
				out.print(",")
			}
			first = false
			out.print("\n  " + text)
			return out.check()
		})
		if err == nil {
			out.print("\n]\n")
			err = out.check()
		}
		if err != nil {
			out.abandon()
			return nil, cancelledIf(ctx, err)
		}
		file, err := out.finish()
		if err != nil {
			return nil, err
		}
		progress(coll, i+1, len(data), n)
		summary.Rows += n
		summary.Objects++
		summary.Files = append(summary.Files, file)
	}
	return summary, nil
}

// writeMongoScript writes a mongosh script: the collections with their
// options and indexes, then the views, then insertMany commands with the
// documents.
func writeMongoScript(ctx context.Context, s *mongodb.Session, req ExportRequest, collections, views []string, progress progressFunc, w *output) (*ExportSummary, error) {
	summary := newExportSummary()
	w.print(scriptComment(req.Source))
	w.print("\nuse " + req.Schema + "\n\n")
	structure := req.Content != ContentData
	withRows := req.Content != ContentStructure
	total := 0
	if structure {
		total += len(collections) + len(views)
	}
	if withRows {
		total += len(collections)
	}
	step := 0
	if structure {
		for _, group := range []struct {
			kind  string
			names []string
		}{{"collection", collections}, {"view", views}} {
			for _, name := range group.names {
				if ctx.Err() != nil {
					return nil, apperr.CancelledErr()
				}
				step++
				progress(name, step, total, 0)
				ddl, err := s.ObjectDDL(ctx, req.Schema, name, group.kind)
				if err != nil {
					if ctx.Err() != nil {
						return nil, apperr.CancelledErr()
					}
					msg := apperr.From(err).Message
					summary.Warnings = append(summary.Warnings, fmt.Sprintf("%s %s: %s", group.kind, name, msg))
					w.print(scriptComment(fmt.Sprintf("%s %s was not scripted: %s", group.kind, name, msg)) + "\n")
					continue
				}
				w.print(scriptComment(group.kind + " " + name))
				for _, line := range rustLines(strings.TrimRightFunc(ddl, unicode.IsSpace)) {
					// The script already switched to the database.
					if !strings.HasPrefix(line, "use ") {
						w.print(line + "\n")
					}
				}
				w.print("\n")
				summary.Objects++
				if err := w.check(); err != nil {
					return nil, err
				}
			}
		}
	}
	if withRows {
		for _, coll := range collections {
			if ctx.Err() != nil {
				return nil, apperr.CancelledErr()
			}
			step++
			current := step
			ref := mongodb.CollectionRef(coll)
			w.print(scriptComment("Documents of " + coll))
			batch := 0
			n, err := s.EachDocument(ctx, req.Schema, coll, func(raw bson.Raw) error {
				if batch == 0 {
					w.print(ref + ".insertMany([\n")
				} else {
					w.print(",\n")
				}
				w.print("  " + mongodb.ShellDocument(raw))
				batch++
				if batch == documentsPerInsert {
					w.print("\n])\n")
					batch = 0
				}
				return w.check()
			})
			if err != nil {
				return nil, cancelledIf(ctx, err)
			}
			if batch > 0 {
				w.print("\n])\n")
			}
			w.print("\n")
			progress(coll, current, total, n)
			summary.Rows += n
			if !structure {
				summary.Objects++
			}
		}
	}
	return summary, nil
}

// importMongo inserts the documents of a JSON file, or the rows of a CSV
// file as documents, into a collection.
func importMongo(ctx context.Context, s *mongodb.Session, req ImportRequest, report func(Progress)) (*ImportSummary, error) {
	raw, err := os.ReadFile(req.Path)
	if err != nil {
		return nil, ioError(err)
	}
	content, _ := textcodec.Decode(raw)
	raw = nil
	lower := strings.ToLower(req.Path)
	trimmed := strings.TrimLeftFunc(strings.TrimPrefix(content, "\uFEFF"), unicode.IsSpace)
	var docs []bson.D
	if strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".ndjson") ||
		strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		if docs, err = mongodb.ParseDocuments(content); err != nil {
			return nil, err
		}
	} else {
		content = ""
		data, err := readFile(req.Path, req.Options)
		if err != nil {
			return nil, err
		}
		docs = csvDocuments(data)
	}
	content = ""
	if req.Replace {
		if err := s.DeleteAll(ctx, req.Schema, req.Table); err != nil {
			return nil, cancelledIf(ctx, err)
		}
	}
	progress := reporter(req.JobID, report)
	done := 0
	for start := 0; start < len(docs); start += importBatch {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		batch := docs[start:min(start+importBatch, len(docs))]
		if err := s.InsertDocuments(ctx, req.Schema, req.Table, batch); err != nil {
			err = cancelledIf(ctx, err)
			if apperr.From(err).Kind == apperr.Cancelled {
				return nil, err
			}
			ae := *apperr.From(err)
			ae.Message = fmt.Sprintf("Documents %d–%d of the file: %s", start+1, start+len(batch), ae.Message)
			if done > 0 {
				ae.Detail = strings.TrimSpace(ae.Detail + fmt.Sprintf(" The first %d documents stayed inserted (MongoDB imports have no transaction).", done))
			}
			return nil, &ae
		}
		done += len(batch)
		progress(req.Table, 1, 1, uint64(done))
	}
	return &ImportSummary{Rows: uint64(done), SkippedColumns: []string{}}, nil
}

// csvDocuments turns CSV rows into documents: one field per column, typed
// by what every value of the column looks like (inferred as for a new
// table). Empty values leave the field out.
func csvDocuments(data *fileData) []bson.D {
	kinds := make([]Inferred, len(data.columns))
	for i := range data.columns {
		kinds[i] = infer(data.rows, i)
	}
	docs := make([]bson.D, 0, len(data.rows))
	for _, r := range data.rows {
		doc := bson.D{}
		for i, name := range data.columns {
			if i >= len(r) || r[i] == nil || strings.TrimSpace(*r[i]) == "" {
				continue
			}
			doc = append(doc, bson.E{Key: name, Value: csvValue(kinds[i], *r[i])})
		}
		docs = append(docs, doc)
	}
	return docs
}

func csvValue(kind Inferred, v string) any {
	t := strings.TrimSpace(v)
	switch kind {
	case InferredInteger:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			if n >= -1<<31 && n < 1<<31 {
				return int32(n)
			}
			return n
		}
	case InferredDecimal:
		if text, ok := number(t); ok {
			if f, err := strconv.ParseFloat(text, 64); err == nil {
				return f
			}
		}
	case InferredBoolean:
		if b, ok := truth(t); ok {
			return b
		}
	case InferredDate, InferredTimestamp:
		if text, ok := temporal(t); ok {
			layout := "2006-01-02"
			if len(text) > 10 {
				layout = "2006-01-02 15:04:05"
			}
			if at, err := time.Parse(layout, text); err == nil {
				return bson.NewDateTimeFromTime(at)
			}
		}
	}
	return v
}
