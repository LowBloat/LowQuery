package sqlserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

func show(c column, v any) string {
	s := formatValue(c, v, binaryPreviewBytes)
	if s == nil {
		return "NULL"
	}
	return *s
}

func TestFloatsUseExponentOnlyAtExtremes(t *testing.T) {
	f := column{dbType: "FLOAT"}
	cases := map[float64]string{
		1.5:      "1.5",
		1e20:     "1E+20",
		1.5e-7:   "1.5E-7",
		0:        "0",
		-12.5:    "-12.5",
		1e15:     "1000000000000000",
		0.00001:  "0.00001",
		-2.5e-10: "-2.5E-10",
		1e100:    "1E+100",
	}
	for v, want := range cases {
		if got := show(f, v); got != want {
			t.Errorf("%v: got %q, want %q", v, got, want)
		}
	}
	// real keeps the shortest text of the 32-bit value.
	if got := show(column{dbType: "REAL"}, float64(float32(0.1))); got != "0.1" {
		t.Errorf("real: %q", got)
	}
}

func TestDatesAndTimes(t *testing.T) {
	utc := func(y int, m time.Month, d, h, mi, s, ns int) time.Time {
		return time.Date(y, m, d, h, mi, s, ns, time.UTC)
	}
	cases := []struct {
		col  column
		v    time.Time
		want string
	}{
		{column{dbType: "DATE"}, utc(1970, 1, 1, 0, 0, 0, 0), "1970-01-01"},
		{column{dbType: "DATE"}, utc(1, 1, 1, 0, 0, 0, 0), "0001-01-01"},
		{column{dbType: "DATE"}, utc(9999, 12, 31, 0, 0, 0, 0), "9999-12-31"},
		{column{dbType: "DATE"}, utc(2023, 4, 15, 0, 0, 0, 0), "2023-04-15"},
		{column{dbType: "TIME", scale: 7}, utc(1, 1, 1, 13, 45, 30, 123456700), "13:45:30.1234567"},
		{column{dbType: "TIME", scale: 2}, utc(1, 1, 1, 13, 45, 30, 120000000), "13:45:30.12"},
		{column{dbType: "TIME", scale: 0}, utc(1, 1, 1, 13, 45, 30, 0), "13:45:30"},
		{column{dbType: "DATETIME2", scale: 3}, utc(2023, 4, 15, 0, 0, 0, 0), "2023-04-15 00:00:00.000"},
		{column{dbType: "DATETIME2", scale: 7}, utc(2024, 5, 1, 13, 45, 30, 123456700), "2024-05-01 13:45:30.1234567"},
		// datetime counts 1/300 s; the driver rounds it to milliseconds.
		{column{dbType: "DATETIME"}, utc(2023, 3, 17, 13, 45, 30, 997000000), "2023-03-17 13:45:30.997"},
		{column{dbType: "DATETIME"}, utc(1900, 1, 1, 0, 0, 0, 7000000), "1900-01-01 00:00:00.007"},
		{column{dbType: "DATETIME"}, utc(1753, 1, 1, 0, 0, 0, 0), "1753-01-01 00:00:00.000"},
		{column{dbType: "SMALLDATETIME"}, utc(2023, 3, 17, 13, 45, 0, 0), "2023-03-17 13:45:00"},
		{column{dbType: "SQL_VARIANT"}, utc(2023, 3, 17, 13, 45, 0, 0), "2023-03-17 13:45:00"},
	}
	for _, c := range cases {
		if got := show(c.col, c.v); got != c.want {
			t.Errorf("%s: got %q, want %q", c.col.dbType, got, c.want)
		}
	}
}

// offsetTime builds a datetimeoffset the way the driver decodes it: the UTC
// wall time shifted by the offset, in a zone of that offset.
func offsetTime(utc time.Time, minutes int) time.Time {
	return time.Date(utc.Year(), utc.Month(), utc.Day(), utc.Hour(), utc.Minute()+minutes, utc.Second(),
		utc.Nanosecond(), time.FixedZone("", minutes*60))
}

func TestDatetimeOffsetShowsLocalTime(t *testing.T) {
	col := column{dbType: "DATETIMEOFFSET", scale: 3}
	utc := time.Date(2023, 4, 15, 22, 30, 0, 123000000, time.UTC)
	cases := map[int]string{
		-180: "2023-04-15 19:30:00.123 -03:00",
		180:  "2023-04-16 01:30:00.123 +03:00",
		330:  "2023-04-16 04:00:00.123 +05:30",
		0:    "2023-04-15 22:30:00.123 +00:00",
	}
	for offset, want := range cases {
		if got := show(col, offsetTime(utc, offset)); got != want {
			t.Errorf("%d: got %q, want %q", offset, got, want)
		}
	}
}

func TestCellsByType(t *testing.T) {
	g := []byte{0xFF, 0x19, 0x96, 0x6F, 0x86, 0x8B, 0x11, 0xD0, 0xB4, 0x2D, 0x00, 0xC0, 0x4F, 0xC9, 0x64, 0xFF}
	cases := []struct {
		col  column
		v    any
		want string
	}{
		{column{dbType: "BIT"}, true, "true"},
		{column{dbType: "BIT"}, false, "false"},
		{column{dbType: "MONEY"}, []byte("-12.5000"), "-12.5000"},
		{column{dbType: "DECIMAL"}, []byte("1234567890123456789012345678.9012345678"), "1234567890123456789012345678.9012345678"},
		{column{dbType: "FLOAT"}, -12.5, "-12.5"},
		{column{dbType: "VARBINARY"}, []byte{0x0a, 0xff}, "0x0AFF"},
		{column{dbType: "VARBINARY"}, []byte{}, "0x"},
		{column{dbType: "UNIQUEIDENTIFIER"}, g, "6F9619FF-8B86-D011-B42D-00C04FC964FF"},
		{column{dbType: "BIGINT"}, int64(9223372036854775807), "9223372036854775807"},
		{column{dbType: "NVARCHAR"}, "ação", "ação"},
		{column{dbType: "INT"}, nil, "NULL"},
	}
	for _, c := range cases {
		if got := show(c.col, c.v); got != c.want {
			t.Errorf("%s %v: got %q, want %q", c.col.dbType, c.v, got, c.want)
		}
	}
}

func TestBinaryPreviewAndFullValues(t *testing.T) {
	data := make([]byte, binaryPreviewBytes+10)
	col := column{dbType: "VARBINARY"}
	preview := *formatValue(col, data, drivers.BinaryLimit(context.Background(), binaryPreviewBytes))
	if !strings.HasSuffix(preview, "… (32778 bytes)") || len(preview) != 2+2*binaryPreviewBytes+len("… (32778 bytes)") {
		t.Errorf("preview: %d characters, ends %q", len(preview), preview[len(preview)-20:])
	}
	full := *formatValue(col, data, drivers.BinaryLimit(drivers.WithFullValues(context.Background()), binaryPreviewBytes))
	if len(full) != 2+2*len(data) || strings.Contains(full, "…") {
		t.Errorf("full value: %d characters", len(full))
	}
}

func TestColumnLabelsAndKinds(t *testing.T) {
	cases := []struct {
		dbType string
		label  string
		kind   model.ValueKind
	}{
		{"DECIMAL", "decimal", model.KindNumber},
		{"MONEY", "money", model.KindNumber},
		{"BIT", "bit", model.KindBool},
		{"DATETIME2", "datetime2", model.KindTemporal},
		{"DATETIMEOFFSET", "datetimeoffset", model.KindTemporal},
		{"VARBINARY", "varbinary", model.KindBinary},
		{"UNIQUEIDENTIFIER", "uniqueidentifier", model.KindText},
		{"XML", "xml", model.KindText},
		{"SQL_VARIANT", "sql_variant", model.KindOther},
		{"HIERARCHYID", "hierarchyid", model.KindBinary},
		{"", "null", model.KindOther},
	}
	for _, c := range cases {
		info := column{name: "x", dbType: c.dbType}.info()
		if info.TypeName != c.label || info.Kind != c.kind {
			t.Errorf("%s: %+v", c.dbType, info)
		}
	}
}
