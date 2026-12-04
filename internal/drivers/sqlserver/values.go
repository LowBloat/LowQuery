package sqlserver

import (
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/LowBloat/LowQuery/internal/model"
)

// binaryPreviewBytes is how many bytes of a binary value the grid shows.
const binaryPreviewBytes = 32 * 1024

// previewMark marks a binary value cut by hexPreview.
const previewMark = "… ("

// column is one result column as the driver describes it.
type column struct {
	name string
	// dbType is the driver's type name, uppercase (DATETIME2, MONEY...).
	dbType string
	// scale of time, datetime2 and datetimeoffset columns.
	scale int
}

func (c column) info() model.ColumnInfo {
	return model.ColumnInfo{Name: c.name, TypeName: typeLabel(c.dbType), Kind: valueKind(c.dbType)}
}

// typeLabel is the type name shown in the grid header, as SSMS names it.
func typeLabel(dbType string) string {
	if dbType == "" {
		return "null"
	}
	return strings.ToLower(dbType)
}

func valueKind(dbType string) model.ValueKind {
	switch dbType {
	case "TINYINT", "SMALLINT", "INT", "BIGINT", "REAL", "FLOAT", "MONEY", "SMALLMONEY", "DECIMAL", "NUMERIC":
		return model.KindNumber
	case "BIT":
		return model.KindBool
	case "SMALLDATETIME", "DATETIME", "DATE", "TIME", "DATETIME2", "DATETIMEOFFSET":
		return model.KindTemporal
	case "VARBINARY", "BINARY", "IMAGE":
		return model.KindBinary
	case "VARCHAR", "CHAR", "NVARCHAR", "NCHAR", "TEXT", "NTEXT", "XML", "UNIQUEIDENTIFIER":
		return model.KindText
	case "", "SQL_VARIANT":
		return model.KindOther
	}
	// CLR types (hierarchyid, geometry, geography) arrive as bytes.
	return model.KindBinary
}

// formatValue formats a value the way SSMS shows it, without losing digits.
// limit is the number of binary bytes shown (drivers.BinaryLimit).
func formatValue(c column, v driver.Value, limit int) *string {
	if v == nil {
		return nil
	}
	var s string
	switch x := v.(type) {
	case int64:
		s = strconv.FormatInt(x, 10)
	case float64:
		if c.dbType == "REAL" {
			s = formatFloat(strconv.FormatFloat(x, 'f', -1, 32), x)
		} else {
			s = formatFloat(strconv.FormatFloat(x, 'f', -1, 64), x)
		}
	case bool:
		s = strconv.FormatBool(x)
	case string:
		s = x
	case []byte:
		switch c.dbType {
		// The driver sends decimal, numeric and money values as text with
		// every digit of their scale.
		case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
			s = string(x)
		case "UNIQUEIDENTIFIER":
			s = guid(x)
		default:
			s = hexPreview(x, limit)
		}
	case time.Time:
		s = formatTime(c, x)
	default:
		s = fmt.Sprint(x)
	}
	return &s
}

// formatFloat keeps the shortest round-trip text and switches to the
// exponent form for very large or small values (1E+20, 1.5E-7).
func formatFloat(text string, v float64) string {
	abs := v
	if abs < 0 {
		abs = -abs
	}
	if abs == 0 || (abs >= 1e-5 && abs < 1e16) {
		return text
	}
	exp := strconv.FormatFloat(v, 'e', -1, 64)
	mantissa, e, ok := strings.Cut(exp, "e")
	if !ok {
		return exp
	}
	sign := "+"
	if strings.HasPrefix(e, "-") {
		sign = "-"
	}
	digits := strings.TrimLeft(strings.TrimLeft(e, "+-"), "0")
	if digits == "" {
		digits = "0"
	}
	return mantissa + "E" + sign + digits
}

// guid formats a uniqueidentifier from its wire bytes: the first three
// groups are little-endian.
func guid(b []byte) string {
	if len(b) != 16 {
		return hexPreview(b, len(b))
	}
	return fmt.Sprintf("%02X%02X%02X%02X-%02X%02X-%02X%02X-%02X%02X-%02X%02X%02X%02X%02X%02X",
		b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
}

// hexPreview is uppercase hexadecimal with the 0x prefix, as SSMS shows
// binary values, cut after limit bytes.
func hexPreview(b []byte, limit int) string {
	shown := b
	if len(b) > limit {
		shown = b[:limit]
	}
	var sb strings.Builder
	sb.Grow(2 + 2*len(shown))
	sb.WriteString("0x")
	const digits = "0123456789ABCDEF"
	for _, c := range shown {
		sb.WriteByte(digits[c>>4])
		sb.WriteByte(digits[c&0x0f])
	}
	if len(b) > len(shown) {
		fmt.Fprintf(&sb, "… (%d bytes)", len(b))
	}
	return sb.String()
}

func ymd(t time.Time) string {
	return fmt.Sprintf("%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
}

// clock is hh:mm:ss with scale fractional digits.
func clock(t time.Time, scale int) string {
	s := fmt.Sprintf("%02d:%02d:%02d", t.Hour(), t.Minute(), t.Second())
	if scale > 0 {
		if scale > 9 {
			scale = 9
		}
		frac := t.Nanosecond()
		for i := scale; i < 9; i++ {
			frac /= 10
		}
		s += fmt.Sprintf(".%0*d", scale, frac)
	}
	return s
}

func formatTime(c column, t time.Time) string {
	switch c.dbType {
	case "DATE":
		return ymd(t)
	case "TIME":
		return clock(t, c.scale)
	case "DATETIME2":
		return ymd(t) + " " + clock(t, c.scale)
	case "DATETIMEOFFSET":
		// The driver gives the local time of the stored offset, as SSMS
		// shows it.
		_, offset := t.Zone()
		sign := '+'
		if offset < 0 {
			sign = '-'
			offset = -offset
		}
		minutes := offset / 60
		return fmt.Sprintf("%s %s %c%02d:%02d", ymd(t), clock(t, c.scale), sign, minutes/60, minutes%60)
	case "DATETIME":
		// 1/300 s rounded to milliseconds (.000, .003, .007), as SSMS.
		return ymd(t) + " " + clock(t, 3)
	case "SMALLDATETIME":
		return ymd(t) + " " + clock(t, 0)
	}
	// sql_variant: the scale is not known.
	if t.Nanosecond() == 0 {
		return ymd(t) + " " + clock(t, 0)
	}
	return ymd(t) + " " + clock(t, 7)
}
