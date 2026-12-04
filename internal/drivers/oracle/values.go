package oracle

import (
	"context"
	"database/sql/driver"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	goora "github.com/sijms/go-ora/v2"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

// binaryPreviewBytes is how much of a binary value the grid shows.
const binaryPreviewBytes = 32 * 1024

// column is what the formatting needs from a result column description.
type column struct {
	name     string
	dataType goora.TNSType
	csForm   int
	// Precision and scale as the server describes them; go-ora reports a
	// NUMBER without them as scale 0xFF.
	precision int
	scale     int
	maxLen    int
	charLen   int
	typeName  string
}

func columnOf(p *goora.ParameterInfo) column {
	return column{
		name:      p.Name,
		dataType:  p.DataType,
		csForm:    p.CharsetForm,
		precision: int(p.Precision),
		scale:     int(p.Scale),
		maxLen:    p.MaxLen,
		charLen:   p.MaxCharLen,
		typeName:  p.TypeName,
	}
}

// oraName is the Oracle name of the column's type.
func (c column) oraName() string {
	national := c.csForm == 2
	switch c.dataType {
	case goora.NCHAR, goora.VARCHAR:
		if national {
			return "NVARCHAR2"
		}
		return "VARCHAR2"
	case goora.CHAR, goora.CHARZ:
		if national {
			return "NCHAR"
		}
		return "CHAR"
	case goora.NUMBER, goora.FLOAT, goora.VarNum:
		return "NUMBER"
	case goora.BInteger:
		return "BINARY_INTEGER"
	case goora.LONG, goora.LongVarChar:
		return "LONG"
	case goora.ROWID:
		return "ROWID"
	case goora.UROWID:
		return "UROWID"
	case goora.DATE, goora.OCIDate:
		return "DATE"
	case goora.RAW:
		return "RAW"
	case goora.LongRaw, goora.LongVarRaw:
		return "LONG RAW"
	case goora.IBFloat, goora.BFloat:
		return "BINARY_FLOAT"
	case goora.IBDouble, goora.BDouble:
		return "BINARY_DOUBLE"
	case goora.REFCURSOR, goora.RESULTSET:
		return "CURSOR"
	case goora.OCIClobLocator:
		if national {
			return "NCLOB"
		}
		return "CLOB"
	case goora.OCIBlobLocator:
		return "BLOB"
	case goora.OCIFileLocator:
		return "BFILE"
	case goora.JSON:
		return "JSON"
	case goora.VECTOR:
		return "VECTOR"
	case goora.Boolean:
		return "BOOLEAN"
	case goora.TimeStampDTY, goora.TIMESTAMP:
		return "TIMESTAMP"
	case goora.TimeStampTZ_DTY, goora.TIMESTAMPTZ:
		return "TIMESTAMP WITH TIME ZONE"
	case goora.TimeStampLTZ_DTY, goora.TimeStampeLTZ:
		return "TIMESTAMP WITH LOCAL TIME ZONE"
	case goora.IntervalYM_DTY, goora.IntervalYM:
		return "INTERVAL YEAR TO MONTH"
	case goora.IntervalDS_DTY, goora.IntervalDS:
		return "INTERVAL DAY TO SECOND"
	case goora.XMLType, goora.OCIXMLType:
		if strings.EqualFold(c.typeName, "XMLTYPE") {
			return "XMLTYPE"
		}
		return "OBJECT"
	}
	return "UNKNOWN"
}

// dataTypeName is the type as the grid shows it: VARCHAR2(30), NUMBER(10,2),
// TIMESTAMP(6)...
func (c column) dataTypeName() string {
	switch c.dataType {
	case goora.NCHAR, goora.VARCHAR, goora.CHAR, goora.CHARZ:
		return fmt.Sprintf("%s(%d)", c.oraName(), c.charLen)
	case goora.RAW:
		return fmt.Sprintf("RAW(%d)", c.maxLen)
	case goora.IntervalDS_DTY, goora.IntervalDS:
		return fmt.Sprintf("INTERVAL DAY(%d) TO SECOND(%d)", c.precision, c.scale)
	case goora.IntervalYM_DTY, goora.IntervalYM:
		return fmt.Sprintf("INTERVAL YEAR(%d) TO MONTH", c.precision)
	case goora.NUMBER:
		switch {
		case c.scale == 0xFF || c.precision == 0:
			return "NUMBER"
		case c.scale == 0:
			return fmt.Sprintf("NUMBER(%d)", c.precision)
		default:
			return fmt.Sprintf("NUMBER(%d,%d)", c.precision, int8(c.scale))
		}
	case goora.TimeStampDTY, goora.TIMESTAMP:
		return fmt.Sprintf("TIMESTAMP(%d)", c.scale)
	case goora.TimeStampLTZ_DTY, goora.TimeStampeLTZ:
		return fmt.Sprintf("TIMESTAMP(%d) WITH LOCAL TIME ZONE", c.scale)
	case goora.TimeStampTZ_DTY, goora.TIMESTAMPTZ:
		return fmt.Sprintf("TIMESTAMP(%d) WITH TIME ZONE", c.scale)
	}
	return c.oraName()
}

func (c column) kind() model.ValueKind {
	switch c.dataType {
	case goora.NUMBER, goora.BInteger, goora.FLOAT, goora.VarNum,
		goora.IBFloat, goora.IBDouble, goora.BFloat, goora.BDouble:
		return model.KindNumber
	case goora.Boolean:
		return model.KindBool
	case goora.DATE, goora.OCIDate, goora.TimeStampDTY, goora.TIMESTAMP,
		goora.TimeStampTZ_DTY, goora.TIMESTAMPTZ, goora.TimeStampLTZ_DTY, goora.TimeStampeLTZ,
		goora.IntervalDS_DTY, goora.IntervalDS, goora.IntervalYM_DTY, goora.IntervalYM:
		return model.KindTemporal
	case goora.RAW, goora.LongRaw, goora.LongVarRaw, goora.OCIBlobLocator:
		return model.KindBinary
	case goora.JSON:
		return model.KindJSON
	case goora.CHAR, goora.CHARZ, goora.NCHAR, goora.VARCHAR, goora.LONG, goora.LongVarChar,
		goora.ROWID, goora.UROWID, goora.OCIClobLocator:
		return model.KindText
	}
	return model.KindOther
}

// fractionDigits is the number of fractional second digits of a TIMESTAMP
// column.
func (c column) fractionDigits() int {
	if c.scale < 0 || c.scale > 9 {
		if c.scale == 0xFF {
			return 0
		}
		return 9
	}
	return c.scale
}

func columnInfos(cols []column) []model.ColumnInfo {
	out := make([]model.ColumnInfo, len(cols))
	for i, c := range cols {
		out[i] = model.ColumnInfo{Name: c.name, TypeName: c.dataTypeName(), Kind: c.kind()}
	}
	return out
}

// formatValue turns a value from go-ora into the text the grid shows; nil is
// NULL.
func formatValue(ctx context.Context, c column, v driver.Value) *string {
	if v == nil {
		return nil
	}
	s := formatText(ctx, c, v)
	return &s
}

func formatText(ctx context.Context, c column, v driver.Value) string {
	switch c.dataType {
	case goora.TimeStampTZ_DTY, goora.TIMESTAMPTZ:
		if t, ok := v.(time.Time); ok {
			return formatTimestamp(t, c.fractionDigits(), true)
		}
	case goora.DATE, goora.OCIDate:
		if t, ok := v.(time.Time); ok {
			return formatTimestamp(t, 0, false)
		}
	case goora.TimeStampDTY, goora.TIMESTAMP, goora.TimeStampLTZ_DTY, goora.TimeStampeLTZ:
		if t, ok := v.(time.Time); ok {
			return formatTimestamp(t, c.fractionDigits(), false)
		}
	case goora.IntervalDS_DTY, goora.IntervalDS:
		if s, ok := v.(string); ok {
			return intervalDS(s)
		}
	case goora.IntervalYM_DTY, goora.IntervalYM:
		if s, ok := v.(string); ok {
			return intervalYM(s)
		}
	case goora.NUMBER, goora.BInteger, goora.FLOAT, goora.VarNum:
		if s, ok := v.(string); ok {
			return strings.TrimSuffix(s, ".")
		}
	case goora.VECTOR:
		// INT8 vectors arrive as []uint8.
		if b, ok := v.([]uint8); ok {
			parts := make([]string, len(b))
			for i, n := range b {
				parts[i] = strconv.Itoa(int(int8(n)))
			}
			return "[" + strings.Join(parts, ",") + "]"
		}
	}
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return hexText(ctx, x)
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case float64:
		return formatFloat(x, 64)
	case float32:
		return formatFloat(float64(x), 32)
	case time.Time:
		return formatTimestamp(x, c.fractionDigits(), false)
	case int64:
		return strconv.FormatInt(x, 10)
	case []float32:
		parts := make([]string, len(x))
		for i, f := range x {
			parts[i] = formatFloat(float64(f), 32)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case []float64:
		parts := make([]string, len(x))
		for i, f := range x {
			parts[i] = formatFloat(f, 64)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case *goora.DataSet:
		_ = x.Close()
		return "(cursor)"
	case goora.BFile, *goora.BFile:
		return "(bfile)"
	}
	return "(" + c.dataTypeName() + ")"
}

// formatFloat prints BINARY_FLOAT/DOUBLE with the special names Oracle uses.
func formatFloat(v float64, bits int) string {
	switch {
	case math.IsNaN(v):
		return "Nan"
	case math.IsInf(v, 1):
		return "Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	return strconv.FormatFloat(v, 'f', -1, bits)
}

// formatTimestamp prints `2024-05-01 13:45:00[.123][ +03:00]`, with the
// column's fractional digits. Values with a time zone arrive in the local
// time of their offset.
func formatTimestamp(t time.Time, digits int, withTZ bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%04d-%02d-%02d %02d:%02d:%02d", t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute(), t.Second())
	if digits > 9 {
		digits = 9
	}
	if digits > 0 {
		frac := fmt.Sprintf("%09d", t.Nanosecond())
		b.WriteByte('.')
		b.WriteString(frac[:digits])
	}
	if withTZ {
		_, offset := t.Zone()
		sign := byte('+')
		if offset < 0 {
			sign = '-'
			offset = -offset
		}
		fmt.Fprintf(&b, " %c%02d:%02d", sign, offset/3600, offset%3600/60)
	}
	return b.String()
}

// intervalDS rewrites go-ora's `+DD HH:MI:SS.FFFFFF` as the ISO 8601 text the
// Oracle drivers print: `P3DT4H5M6.000000000S`, every part negative for a
// negative interval.
func intervalDS(s string) string {
	if len(s) < 2 {
		return s
	}
	negative := s[0] == '-'
	var days, hours, minutes, seconds, micros int64
	if _, err := fmt.Sscanf(s[1:], "%d %d:%d:%d.%d", &days, &hours, &minutes, &seconds, &micros); err != nil {
		return s
	}
	nanos := micros * 1000
	if negative {
		days, hours, minutes, seconds, nanos = -days, -hours, -minutes, -seconds, -nanos
	}
	return fmt.Sprintf("P%dDT%dH%dM%d.%09dS", days, hours, minutes, seconds, nanos)
}

// intervalYM rewrites go-ora's `+YY-MM` as `P1Y2M`.
func intervalYM(s string) string {
	if len(s) < 2 {
		return s
	}
	negative := s[0] == '-'
	var years, months int64
	if _, err := fmt.Sscanf(s[1:], "%d-%d", &years, &months); err != nil {
		return s
	}
	if negative {
		years, months = -years, -months
	}
	return fmt.Sprintf("P%dY%dM", years, months)
}

// hexText is uppercase hexadecimal, the way SQL*Plus displays RAW, cut to
// the preview size unless ctx asks for full values.
func hexText(ctx context.Context, data []byte) string {
	limit := drivers.BinaryLimit(ctx, binaryPreviewBytes)
	shown := data
	if len(shown) > limit {
		shown = shown[:limit]
	}
	const digits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(shown)*2 + 24)
	for _, c := range shown {
		b.WriteByte(digits[c>>4])
		b.WriteByte(digits[c&0x0F])
	}
	if len(data) > len(shown) {
		fmt.Fprintf(&b, "… (%d bytes)", len(data))
	}
	return b.String()
}
