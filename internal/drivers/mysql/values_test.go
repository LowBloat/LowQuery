package mysql

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/LowBloat/LowQuery/internal/model"
)

func strOrNil(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestColumnDefaultsBecomeSQL(t *testing.T) {
	cases := []struct {
		value, extra string
		mariadb      bool
		want         string
	}{
		// MySQL: bare values, expressions marked DEFAULT_GENERATED.
		{"it's", "", false, "'it''s'"},
		{`a\b`, "", false, `'a\\b'`},
		{"0", "", false, "'0'"},
		{"b'1'", "", false, "b'1'"},
		{"CURRENT_TIMESTAMP", "DEFAULT_GENERATED", false, "CURRENT_TIMESTAMP"},
		{"uuid()", "DEFAULT_GENERATED", false, "(uuid())"},
		// MariaDB: already SQL, with NULL spelled out.
		{"'x'", "", true, "'x'"},
		{"NULL", "", true, "<nil>"},
	}
	for _, c := range cases {
		if got := strOrNil(defaultExpr(c.value, c.extra, c.mariadb)); got != c.want {
			t.Errorf("defaultExpr(%q, %q, %v) = %s, want %s", c.value, c.extra, c.mariadb, got, c.want)
		}
	}
}

func TestFindsSyntaxErrorPosition(t *testing.T) {
	msg := func(near string, line int) string {
		return "You have an error in your SQL syntax; check the manual that corresponds to your " +
			"MySQL server version for the right syntax to use near '" + near + "' at line " + strconv.Itoa(line)
	}
	pos := func(p *int) int {
		if p == nil {
			return -1
		}
		return *p
	}
	cases := []struct {
		sql, message string
		want         int
	}{
		{"SELECT *\nFROMM lq_x", msg("FROMM lq_x", 2), 9},
		// Cut snippet: located from the reported line on.
		{"select 1 x,\n  2 y fromm t where a = 'é' and b = 1", msg("fromm t where", 2), 18},
		{"select 1 +", msg("", 1), 10},
		// Earlier text on the same line equal to a short suffix.
		{"select 'é', 1 1", msg("1", 1), 14},
		{"select 'é', 1 1", "Unknown column 'x' in 'field list'", -1},
		// Quotes inside the snippet.
		{"selec 'a' from t", msg("selec 'a' from t", 1), 0},
	}
	for _, c := range cases {
		if got := pos(errorPosition(c.sql, c.message)); got != c.want {
			t.Errorf("errorPosition(%q) = %d, want %d", c.sql, got, c.want)
		}
	}
}

func TestFormatsValues(t *testing.T) {
	limit := binaryPreviewBytes
	cases := []struct {
		typ     byte
		charset uint16
		value   []byte
		want    string
	}{
		{typeBlob, 63, []byte{0, 0xff, 0x10}, "0x00FF10"},
		{typeVarString, 63, []byte{0xca, 0xfe}, "0xCAFE"},
		{typeVarString, 255, []byte("ação"), "ação"},
		{typeBlob, 255, []byte("text"), "text"},
		{typeBit, 63, []byte{0x15}, "21"},
		{typeBit, 63, []byte{1, 0}, "256"},
		{typeJSON, 63, []byte(`{"a": 1}`), `{"a": 1}`},
		{typeNewDecimal, 63, []byte("12345678901234567890.123456789"), "12345678901234567890.123456789"},
		{typeDateTime, 63, []byte("0000-00-00 00:00:00"), "0000-00-00 00:00:00"},
		{typeGeometry, 63, []byte{1, 2}, "0x0102"},
		{typeVarString, 33, []byte{0xff, 'a'}, "�a"},
	}
	for _, c := range cases {
		if got := formatBytes(c.typ, c.charset, c.value, limit); got != c.want {
			t.Errorf("formatBytes(%d, %d, %v) = %q, want %q", c.typ, c.charset, c.value, got, c.want)
		}
	}
	var v []byte
	for _, f := range []float32{1.5, -2} {
		v = binary.LittleEndian.AppendUint32(v, math.Float32bits(f))
	}
	if got := formatBytes(typeVector, 63, v, limit); got != "[1.5,-2]" {
		t.Errorf("vector: %q", got)
	}
	big := make([]byte, binaryPreviewBytes+1)
	if got := formatBytes(typeBlob, 63, big, limit); !strings.HasSuffix(got,
		"… ("+strconv.Itoa(binaryPreviewBytes+1)+" bytes)") {
		t.Errorf("preview: ...%q", got[len(got)-30:])
	}
	if got := formatBytes(typeBlob, 63, big, math.MaxInt); len(got) != 2+2*len(big) {
		t.Errorf("full value: %d characters", len(got))
	}
}

func TestNamesAndKinds(t *testing.T) {
	names := []struct {
		typ     byte
		flags   uint16
		charset uint16
		want    string
	}{
		{typeLongLong, flagUnsigned, 63, "BIGINT UNSIGNED"},
		{typeVarString, 0, 63, "VARBINARY"},
		{typeVarString, 0, 255, "VARCHAR"},
		{typeBlob, 0, 63, "BLOB"},
		{typeBlob, 0, 45, "TEXT"},
		{typeString, flagEnum, 45, "ENUM"},
		{typeBit, flagUnsigned, 63, "BIT"},
		{typeNewDecimal, 0, 63, "DECIMAL"},
	}
	for _, c := range names {
		if got := typeName(c.typ, c.flags, c.charset); got != c.want {
			t.Errorf("typeName(%d, %d, %d) = %q, want %q", c.typ, c.flags, c.charset, got, c.want)
		}
	}
	kinds := []struct {
		typ     byte
		charset uint16
		want    model.ValueKind
	}{
		{typeNewDecimal, 63, model.KindNumber},
		{typeDateTime, 63, model.KindTemporal},
		{typeJSON, 63, model.KindJSON},
		{typeBlob, 63, model.KindBinary},
		{typeBlob, 255, model.KindText},
		{typeEnum, 33, model.KindText},
		{typeNull, 63, model.KindOther},
	}
	for _, c := range kinds {
		if got := valueKind(c.typ, c.charset); got != c.want {
			t.Errorf("valueKind(%d, %d) = %q, want %q", c.typ, c.charset, got, c.want)
		}
	}
}

func TestVersionsAndStatementKinds(t *testing.T) {
	versions := map[string]string{
		"8.4.2":                   "MySQL 8.4.2",
		"8.0.36-0ubuntu0.22.04.1": "MySQL 8.0.36",
		"11.4.2-MariaDB-ubu2404":  "MariaDB 11.4.2",
		"5.5.5-10.6.12-MariaDB":   "MariaDB 10.6.12",
	}
	for in, want := range versions {
		if got := productVersion(in); got != want {
			t.Errorf("productVersion(%q) = %q, want %q", in, got, want)
		}
	}
	for sql, want := range map[string]bool{
		"  select 1":                                     true,
		"WITH x AS (SELECT 1) SELECT * FROM x":           true,
		"-- c\n# d\n/* e */ (SELECT 1) UNION (SELECT 2)": true,
		"UPDATE t SET a = 1":                             false,
		"CALL p()":                                       false,
	} {
		if got := isSelectLike(sql); got != want {
			t.Errorf("isSelectLike(%q) = %v", sql, got)
		}
	}
	if got := prepareSQL("select 1 ;\n "); got != "select 1" {
		t.Errorf("prepareSQL: %q", got)
	}
}

func TestSpotsSetOperationsAndDDL(t *testing.T) {
	for sql, want := range map[string]bool{
		"select a from t union select a from u":                          true,
		"(SELECT 1)\nINTERSECT\n(SELECT 2)":                              true,
		"select 'union', \"except\", `intersect` from t":                 false,
		"select 'it\\'s union' from t":                                   false,
		"select a -- union\n, b # except\n /* intersect */ from reunion": false,
		// 1--1 is arithmetic, not a comment.
		"select 1--1\nunion select 2": true,
	} {
		if got := hasSetOperation(sql); got != want {
			t.Errorf("hasSetOperation(%q) = %v", sql, got)
		}
	}
	for sql, want := range map[string]bool{
		"select * from t":         true,
		"values row(1)":           false,
		"show tables":             false,
		"select 1 union select 2": false,
	} {
		if got := mayBeEditable(sql); got != want {
			t.Errorf("mayBeEditable(%q) = %v", sql, got)
		}
	}
	if !isDDL("alter table t add primary key (id)") || isDDL("select 1") {
		t.Error("isDDL")
	}
}

func TestCatalogQueryUsesHexLiterals(t *testing.T) {
	if got := stringLiteral("a'b\\"); got != "_utf8mb4 X'6127625C'" {
		t.Errorf("stringLiteral: %s", got)
	}
	if got := stringLiteral(""); got != "_utf8mb4 X''" {
		t.Errorf("stringLiteral empty: %s", got)
	}
	sql := catalogSQL("db", "t")
	if n := strings.Count(sql, "TABLE_SCHEMA = _utf8mb4 X'6462'"); n != 3 {
		t.Errorf("schema filter %d times", n)
	}
	if n := strings.Count(sql, ";"); n != 2 {
		t.Errorf("%d semicolons", n)
	}
	got := bindLiterals("SELECT '?', `a?`, \"?\\\"?\" FROM t WHERE a = ? AND b = ? AND c = ?", "x", "y")
	want := "SELECT '?', `a?`, \"?\\\"?\" FROM t WHERE a = _utf8mb4 X'78' AND b = _utf8mb4 X'79' AND c = ?"
	if got != want {
		t.Errorf("bindLiterals:\n got %s\nwant %s", got, want)
	}
}
