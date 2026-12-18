package mongodb

// BSON values as text. Inside documents and arrays values are written the
// way mongosh reads them (literal.go), so a cell can be pasted into a query
// or edited and saved without changing its type: longs are NumberLong(...),
// decimals NumberDecimal("..."), dates ISODate("..."), doubles keep a point
// (1.0) so they do not come back as ints.
//
// A top-level field is easier to read: numbers, dates and strings are shown
// bare, and the column's type puts them back when the grid saves an edit
// (edit.go).

import (
	"encoding/base64"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/LowBloat/LowQuery/internal/model"
)

// typeName is the name $type uses for a BSON type.
func typeName(t bson.Type) string {
	switch t {
	case bson.TypeDouble:
		return "double"
	case bson.TypeString:
		return "string"
	case bson.TypeEmbeddedDocument:
		return "object"
	case bson.TypeArray:
		return "array"
	case bson.TypeBinary:
		return "binData"
	case bson.TypeUndefined:
		return "undefined"
	case bson.TypeObjectID:
		return "objectId"
	case bson.TypeBoolean:
		return "bool"
	case bson.TypeDateTime:
		return "date"
	case bson.TypeNull:
		return "null"
	case bson.TypeRegex:
		return "regex"
	case bson.TypeDBPointer:
		return "dbPointer"
	case bson.TypeJavaScript:
		return "javascript"
	case bson.TypeSymbol:
		return "symbol"
	case bson.TypeCodeWithScope:
		return "javascriptWithScope"
	case bson.TypeInt32:
		return "int"
	case bson.TypeTimestamp:
		return "timestamp"
	case bson.TypeInt64:
		return "long"
	case bson.TypeDecimal128:
		return "decimal"
	case bson.TypeMinKey:
		return "minKey"
	case bson.TypeMaxKey:
		return "maxKey"
	}
	return "unknown"
}

// kindOf is the grid's column kind for a BSON type.
func kindOf(t bson.Type) model.ValueKind {
	switch t {
	case bson.TypeDouble, bson.TypeInt32, bson.TypeInt64, bson.TypeDecimal128:
		return model.KindNumber
	case bson.TypeString, bson.TypeSymbol:
		return model.KindText
	case bson.TypeBoolean:
		return model.KindBool
	case bson.TypeDateTime, bson.TypeTimestamp:
		return model.KindTemporal
	case bson.TypeBinary:
		return model.KindBinary
	case bson.TypeEmbeddedDocument, bson.TypeArray:
		return model.KindJSON
	}
	return model.KindOther
}

// formatter writes values; binary data beyond binLimit bytes is cut (the
// grid's preview).
type formatter struct {
	binLimit int
	// json writes Extended JSON (relaxed, but longs keep their type)
	// instead of shell syntax.
	json bool
}

// cell is a top-level field as the grid shows it; nil for null and
// undefined.
func (f formatter) cell(v bson.RawValue) *string {
	var s string
	switch v.Type {
	case bson.TypeNull, bson.TypeUndefined:
		return nil
	case bson.TypeString:
		s = v.StringValue()
	case bson.TypeSymbol:
		s = v.Symbol()
	case bson.TypeInt32:
		s = strconv.FormatInt(int64(v.Int32()), 10)
	case bson.TypeInt64:
		s = strconv.FormatInt(v.Int64(), 10)
	case bson.TypeDouble:
		s = formatDouble(v.Double())
	case bson.TypeDecimal128:
		s = v.Decimal128().String()
	case bson.TypeBoolean:
		s = strconv.FormatBool(v.Boolean())
	case bson.TypeDateTime:
		s = formatDate(v.DateTime())
	default:
		var b strings.Builder
		f.write(&b, v)
		s = b.String()
	}
	return &s
}

// text is any value in shell syntax.
func (f formatter) text(v bson.RawValue) string {
	var b strings.Builder
	f.write(&b, v)
	return b.String()
}

func (f formatter) write(b *strings.Builder, v bson.RawValue) {
	if f.json && f.writeJSON(b, v) {
		return
	}
	switch v.Type {
	case bson.TypeEmbeddedDocument:
		f.writeDoc(b, v.Document())
	case bson.TypeArray:
		values, err := v.Array().Values()
		if err != nil {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range values {
			if i > 0 {
				b.WriteString(", ")
			}
			f.write(b, e)
		}
		b.WriteByte(']')
	case bson.TypeString:
		writeString(b, v.StringValue())
	case bson.TypeSymbol:
		writeString(b, v.Symbol())
	case bson.TypeInt32:
		b.WriteString(strconv.FormatInt(int64(v.Int32()), 10))
	case bson.TypeInt64:
		b.WriteString("NumberLong(")
		n := v.Int64()
		// Beyond 2^53 a JavaScript number would round the digits.
		if n > 1<<53 || n < -(1<<53) {
			writeString(b, strconv.FormatInt(n, 10))
		} else {
			b.WriteString(strconv.FormatInt(n, 10))
		}
		b.WriteByte(')')
	case bson.TypeDouble:
		d := v.Double()
		s := formatDouble(d)
		b.WriteString(s)
		if !math.IsInf(d, 0) && !math.IsNaN(d) && !strings.ContainsAny(s, ".e") {
			b.WriteString(".0")
		}
	case bson.TypeDecimal128:
		b.WriteString("NumberDecimal(")
		writeString(b, v.Decimal128().String())
		b.WriteByte(')')
	case bson.TypeBoolean:
		b.WriteString(strconv.FormatBool(v.Boolean()))
	case bson.TypeNull:
		b.WriteString("null")
	case bson.TypeUndefined:
		b.WriteString("undefined")
	case bson.TypeDateTime:
		ms := v.DateTime()
		if t := time.UnixMilli(ms).UTC(); t.Year() < 0 || t.Year() > 9999 {
			b.WriteString("new Date(" + strconv.FormatInt(ms, 10) + ")")
			return
		}
		b.WriteString("ISODate(")
		writeString(b, formatDate(ms))
		b.WriteByte(')')
	case bson.TypeObjectID:
		b.WriteString(`ObjectId("` + v.ObjectID().Hex() + `")`)
	case bson.TypeBinary:
		sub, data := v.Binary()
		f.writeBinary(b, sub, data)
	case bson.TypeRegex:
		pattern, options := v.Regex()
		if pattern != "" && !strings.ContainsAny(pattern, "/\n\r") && !strings.HasPrefix(pattern, "*") {
			b.WriteString("/" + pattern + "/" + options)
			return
		}
		b.WriteString("RegExp(")
		writeString(b, pattern)
		if options != "" {
			b.WriteString(", ")
			writeString(b, options)
		}
		b.WriteByte(')')
	case bson.TypeTimestamp:
		t, i := v.Timestamp()
		b.WriteString("Timestamp({t: " + strconv.FormatUint(uint64(t), 10) + ", i: " + strconv.FormatUint(uint64(i), 10) + "})")
	case bson.TypeMinKey:
		b.WriteString("MinKey()")
	case bson.TypeMaxKey:
		b.WriteString("MaxKey()")
	case bson.TypeJavaScript:
		b.WriteString("Code(")
		writeString(b, v.JavaScript())
		b.WriteByte(')')
	case bson.TypeCodeWithScope:
		code, scope := v.CodeWithScope()
		b.WriteString("Code(")
		writeString(b, code)
		b.WriteString(", ")
		f.writeDoc(b, scope)
		b.WriteByte(')')
	case bson.TypeDBPointer:
		ns, id := v.DBPointer()
		b.WriteString("DBPointer(")
		writeString(b, ns)
		b.WriteString(`, ObjectId("` + id.Hex() + `"))`)
	default:
		b.WriteString(v.String())
	}
}

func (f formatter) writeDoc(b *strings.Builder, doc bson.Raw) {
	elems, err := doc.Elements()
	if err != nil || len(elems) == 0 {
		b.WriteString("{}")
		return
	}
	b.WriteByte('{')
	for i, e := range elems {
		if i > 0 {
			b.WriteString(", ")
		}
		writeString(b, e.Key())
		b.WriteString(": ")
		f.write(b, e.Value())
	}
	b.WriteByte('}')
}

func (f formatter) writeBinary(b *strings.Builder, sub byte, data []byte) {
	if sub == bson.TypeBinaryUUID && len(data) == 16 {
		h := hex.EncodeToString(data)
		b.WriteString(`UUID("` + h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:] + `")`)
		return
	}
	cut := f.binLimit > 0 && len(data) > f.binLimit
	if cut {
		data = data[:f.binLimit]
	}
	b.WriteString("BinData(" + strconv.Itoa(int(sub)) + `, "` + base64.StdEncoding.EncodeToString(data))
	if cut {
		b.WriteString("…")
	}
	b.WriteString(`")`)
}

// formatDouble writes a double the way JavaScript does: plain digits
// between 1e-6 and 1e21, an exponent outside, the shortest text that reads
// back to the same number.
func formatDouble(d float64) string {
	switch {
	case math.IsNaN(d):
		return "NaN"
	case math.IsInf(d, 1):
		return "Infinity"
	case math.IsInf(d, -1):
		return "-Infinity"
	case d == 0:
		if math.Signbit(d) {
			return "-0"
		}
		return "0"
	}
	if a := math.Abs(d); a >= 1e21 || a < 1e-6 {
		return strconv.FormatFloat(d, 'e', -1, 64)
	}
	return strconv.FormatFloat(d, 'f', -1, 64)
}

// formatDate is the ISO 8601 form mongosh prints, in UTC with
// milliseconds.
func formatDate(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// writeString writes a JSON string (which JavaScript reads too).
func writeString(b *strings.Builder, s string) {
	const hexDigits = "0123456789abcdef"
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
		case '\u2028', '\u2029':
			b.WriteString(`\u202` + string(hexDigits[r&0xF]))
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[r>>4])
				b.WriteByte(hexDigits[r&0xF])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// quoted is s as a JSON string.
func quoted(s string) string {
	var b strings.Builder
	writeString(&b, s)
	return b.String()
}

// literal is a Go value (from the parser or built here) in shell syntax.
func literal(v any) string {
	t, data, err := bson.MarshalValue(v)
	if err != nil {
		return "null"
	}
	return formatter{}.text(bson.RawValue{Type: t, Value: data})
}

// writeJSON writes the values whose Extended JSON differs from shell
// syntax; false leaves the value to write (documents, arrays, strings,
// ints, booleans, null).
func (f formatter) writeJSON(b *strings.Builder, v bson.RawValue) bool {
	wrap := func(key, value string) {
		b.WriteString(`{"` + key + `": ` + value + "}")
	}
	switch v.Type {
	case bson.TypeInt64:
		wrap("$numberLong", quoted(strconv.FormatInt(v.Int64(), 10)))
	case bson.TypeDouble:
		d := v.Double()
		if math.IsInf(d, 0) || math.IsNaN(d) {
			wrap("$numberDouble", quoted(formatDouble(d)))
			return true
		}
		return false
	case bson.TypeDecimal128:
		wrap("$numberDecimal", quoted(v.Decimal128().String()))
	case bson.TypeDateTime:
		ms := v.DateTime()
		if t := time.UnixMilli(ms).UTC(); t.Year() >= 1970 && t.Year() <= 9999 {
			wrap("$date", quoted(formatDate(ms)))
		} else {
			wrap("$date", `{"$numberLong": `+quoted(strconv.FormatInt(ms, 10))+"}")
		}
	case bson.TypeObjectID:
		wrap("$oid", quoted(v.ObjectID().Hex()))
	case bson.TypeBinary:
		sub, data := v.Binary()
		wrap("$binary", `{"base64": `+quoted(base64.StdEncoding.EncodeToString(data))+`, "subType": `+quoted(hex.EncodeToString([]byte{sub}))+"}")
	case bson.TypeRegex:
		p, o := v.Regex()
		wrap("$regularExpression", `{"pattern": `+quoted(p)+`, "options": `+quoted(o)+"}")
	case bson.TypeTimestamp:
		t, i := v.Timestamp()
		wrap("$timestamp", `{"t": `+strconv.FormatUint(uint64(t), 10)+`, "i": `+strconv.FormatUint(uint64(i), 10)+"}")
	case bson.TypeMinKey:
		wrap("$minKey", "1")
	case bson.TypeMaxKey:
		wrap("$maxKey", "1")
	case bson.TypeUndefined:
		wrap("$undefined", "true")
	case bson.TypeJavaScript:
		wrap("$code", quoted(v.JavaScript()))
	case bson.TypeSymbol:
		wrap("$symbol", quoted(v.Symbol()))
	case bson.TypeCodeWithScope:
		code, scope := v.CodeWithScope()
		var sb strings.Builder
		f.writeDoc(&sb, scope)
		b.WriteString(`{"$code": ` + quoted(code) + `, "$scope": ` + sb.String() + "}")
	case bson.TypeDBPointer:
		ns, id := v.DBPointer()
		wrap("$dbPointer", `{"$ref": `+quoted(ns)+`, "$id": {"$oid": `+quoted(id.Hex())+"}}")
	default:
		return false
	}
	return true
}
