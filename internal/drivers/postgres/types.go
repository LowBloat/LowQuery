package postgres

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/LowBloat/LowQuery/internal/model"
)

// Built-in type OIDs the decoder and the value kinds know by number.
const (
	oidBool          = 16
	oidBytea         = 17
	oidChar          = 18
	oidName          = 19
	oidInt8          = 20
	oidInt2          = 21
	oidInt4          = 23
	oidRegproc       = 24
	oidText          = 25
	oidOID           = 26
	oidTID           = 27
	oidXID           = 28
	oidCID           = 29
	oidJSON          = 114
	oidXML           = 142
	oidPoint         = 600
	oidLseg          = 601
	oidBox           = 603
	oidLine          = 628
	oidCIDR          = 650
	oidFloat4        = 700
	oidFloat8        = 701
	oidUnknown       = 705
	oidCircle        = 718
	oidMacaddr8      = 774
	oidMoney         = 790
	oidMacaddr       = 829
	oidInet          = 869
	oidBpchar        = 1042
	oidVarchar       = 1043
	oidDate          = 1082
	oidTime          = 1083
	oidTimestamp     = 1114
	oidTimestamptz   = 1184
	oidInterval      = 1186
	oidTimetz        = 1266
	oidBit           = 1560
	oidVarbit        = 1562
	oidNumeric       = 1700
	oidRefcursor     = 1790
	oidRegprocedure  = 2202
	oidRegoper       = 2203
	oidRegoperator   = 2204
	oidRegclass      = 2205
	oidRegtype       = 2206
	oidRecord        = 2249
	oidCstring       = 2275
	oidVoid          = 2278
	oidUUID          = 2950
	oidPgLsn         = 3220
	oidRegconfig     = 3734
	oidRegdictionary = 3769
	oidJSONB         = 3802
	oidJSONPath      = 4072
	oidRegnamespace  = 4089
	oidRegrole       = 4096
	oidRegcollation  = 4191
	oidXID8          = 5069
)

type typeKind uint8

const (
	kindSimple typeKind = iota
	kindPseudo
	kindEnum
	kindDomain
	kindArray
	kindRange
	kindMultirange
	kindComposite
)

// pgType is what the driver knows about a type OID.
type pgType struct {
	oid    uint32
	name   string
	schema string
	kind   typeKind
	// Base type of a domain, member of an array, subtype of a range or
	// multirange.
	elem uint32
	// Field types of a composite type.
	fields []uint32
}

// typeSet holds the types read from the catalog; built-in types are
// looked up in builtinTypes.
type typeSet map[uint32]*pgType

// get returns the type of oid; an OID nobody knows is a simple type
// without a name (its values are shown as text or hex).
func (ts typeSet) get(oid uint32) *pgType {
	if t := ts[oid]; t != nil {
		return t
	}
	if t := builtinTypes[oid]; t != nil {
		return t
	}
	return &pgType{oid: oid}
}

func (ts typeSet) known(oid uint32) bool {
	return ts[oid] != nil || builtinTypes[oid] != nil
}

// valueKind is the column category the grid uses.
func (ts typeSet) valueKind(oid uint32) model.ValueKind {
	t := ts.get(oid)
	switch t.kind {
	case kindDomain:
		if t.elem != oid {
			return ts.valueKind(t.elem)
		}
	case kindEnum:
		return model.KindText
	case kindArray, kindRange, kindMultirange, kindComposite:
		return model.KindOther
	}
	switch oid {
	case oidInt2, oidInt4, oidInt8, oidFloat4, oidFloat8, oidNumeric, oidMoney, oidOID, oidXID,
		oidXID8, oidCID:
		return model.KindNumber
	case oidBool:
		return model.KindBool
	case oidDate, oidTime, oidTimetz, oidTimestamp, oidTimestamptz, oidInterval:
		return model.KindTemporal
	case oidBytea:
		return model.KindBinary
	case oidJSON, oidJSONB, oidJSONPath:
		return model.KindJSON
	case oidText, oidVarchar, oidBpchar, oidName, oidChar, oidUUID, oidXML, oidUnknown, oidCstring:
		return model.KindText
	}
	return model.KindOther
}

// label is the readable type name: varchar, int4[], schema.type.
func (ts typeSet) label(oid uint32) string {
	t := ts.get(oid)
	if t.kind == kindArray && t.elem != oid {
		return ts.label(t.elem) + "[]"
	}
	switch t.schema {
	case "pg_catalog", "public", "":
		return t.name
	}
	return t.schema + "." + t.name
}

// builtinTypes are the types every server has, by OID. Any other type is
// read from the catalog the first time a result uses it; anonymous records
// decode their fields with these only.
var builtinTypes = map[uint32]*pgType{}

func init() {
	scalars := []struct {
		oid  uint32
		name string
		kind typeKind
	}{
		{oidBool, "bool", kindSimple}, {oidBytea, "bytea", kindSimple}, {oidChar, "char", kindSimple},
		{oidName, "name", kindSimple}, {oidInt8, "int8", kindSimple}, {oidInt2, "int2", kindSimple},
		{oidInt4, "int4", kindSimple}, {oidRegproc, "regproc", kindSimple}, {oidText, "text", kindSimple},
		{oidOID, "oid", kindSimple}, {oidTID, "tid", kindSimple}, {oidXID, "xid", kindSimple},
		{oidCID, "cid", kindSimple}, {oidJSON, "json", kindSimple}, {oidXML, "xml", kindSimple},
		{oidPoint, "point", kindSimple}, {oidLseg, "lseg", kindSimple}, {602, "path", kindSimple},
		{oidBox, "box", kindSimple}, {604, "polygon", kindSimple}, {oidLine, "line", kindSimple},
		{oidCIDR, "cidr", kindSimple}, {oidFloat4, "float4", kindSimple}, {oidFloat8, "float8", kindSimple},
		{oidUnknown, "unknown", kindPseudo}, {oidCircle, "circle", kindSimple},
		{oidMacaddr8, "macaddr8", kindSimple}, {oidMoney, "money", kindSimple},
		{oidMacaddr, "macaddr", kindSimple}, {oidInet, "inet", kindSimple}, {1033, "aclitem", kindSimple},
		{oidBpchar, "bpchar", kindSimple}, {oidVarchar, "varchar", kindSimple}, {oidDate, "date", kindSimple},
		{oidTime, "time", kindSimple}, {oidTimestamp, "timestamp", kindSimple},
		{oidTimestamptz, "timestamptz", kindSimple}, {oidInterval, "interval", kindSimple},
		{oidTimetz, "timetz", kindSimple}, {oidBit, "bit", kindSimple}, {oidVarbit, "varbit", kindSimple},
		{oidNumeric, "numeric", kindSimple}, {oidRefcursor, "refcursor", kindSimple},
		{oidRegprocedure, "regprocedure", kindSimple}, {oidRegoper, "regoper", kindSimple},
		{oidRegoperator, "regoperator", kindSimple}, {oidRegclass, "regclass", kindSimple},
		{oidRegtype, "regtype", kindSimple}, {oidRecord, "record", kindPseudo},
		{oidCstring, "cstring", kindPseudo}, {oidVoid, "void", kindPseudo}, {oidUUID, "uuid", kindSimple},
		{oidPgLsn, "pg_lsn", kindSimple}, {3614, "tsvector", kindSimple},
		{oidRegconfig, "regconfig", kindSimple}, {oidRegdictionary, "regdictionary", kindSimple},
		{oidJSONB, "jsonb", kindSimple}, {oidJSONPath, "jsonpath", kindSimple},
		{oidRegnamespace, "regnamespace", kindSimple}, {oidRegrole, "regrole", kindSimple},
		{oidRegcollation, "regcollation", kindSimple}, {oidXID8, "xid8", kindSimple},
	}
	for _, s := range scalars {
		builtinTypes[s.oid] = &pgType{oid: s.oid, name: s.name, schema: "pg_catalog", kind: s.kind}
	}
	ranges := []struct {
		oid  uint32
		name string
		sub  uint32
	}{
		{3904, "int4range", oidInt4}, {3906, "numrange", oidNumeric}, {3908, "tsrange", oidTimestamp},
		{3910, "tstzrange", oidTimestamptz}, {3912, "daterange", oidDate}, {3926, "int8range", oidInt8},
	}
	for _, r := range ranges {
		builtinTypes[r.oid] = &pgType{oid: r.oid, name: r.name, schema: "pg_catalog", kind: kindRange, elem: r.sub}
	}
	multiranges := []struct {
		oid  uint32
		name string
		sub  uint32
	}{
		{4451, "int4multirange", oidInt4}, {4532, "nummultirange", oidNumeric},
		{4533, "tsmultirange", oidTimestamp}, {4534, "tstzmultirange", oidTimestamptz},
		{4535, "datemultirange", oidDate}, {4536, "int8multirange", oidInt8},
	}
	for _, r := range multiranges {
		builtinTypes[r.oid] = &pgType{oid: r.oid, name: r.name, schema: "pg_catalog", kind: kindMultirange, elem: r.sub}
	}
	// Array type OID → member OID.
	arrays := []struct{ oid, member uint32 }{
		{143, oidXML}, {199, oidJSON}, {271, oidXID8}, {629, oidLine}, {651, oidCIDR}, {719, oidCircle},
		{791, oidMoney}, {1000, oidBool}, {1001, oidBytea}, {1002, oidChar}, {1003, oidName},
		{1005, oidInt2}, {1007, oidInt4}, {1009, oidText}, {1010, oidTID}, {1011, oidXID},
		{1012, oidCID}, {1014, oidBpchar}, {1015, oidVarchar}, {1016, oidInt8}, {1017, oidPoint},
		{1018, oidLseg}, {1019, 602}, {1020, oidBox}, {1021, oidFloat4}, {1022, oidFloat8},
		{1027, 604}, {1028, oidOID}, {1034, 1033}, {1040, oidMacaddr}, {1041, oidInet},
		{1115, oidTimestamp}, {1182, oidDate}, {1183, oidTime}, {1185, oidTimestamptz},
		{1187, oidInterval}, {1231, oidNumeric}, {1270, oidTimetz}, {1561, oidBit}, {1563, oidVarbit},
		{2287, oidRecord}, {2951, oidUUID}, {3643, 3614}, {3807, oidJSONB}, {4073, oidJSONPath},
		{3905, 3904}, {3907, 3906}, {3909, 3908}, {3911, 3910}, {3913, 3912}, {3927, 3926},
		{6150, 4451}, {6151, 4532}, {6152, 4533}, {6153, 4534}, {6155, 4535}, {6157, 4536},
	}
	for _, a := range arrays {
		builtinTypes[a.oid] = &pgType{
			oid: a.oid, name: "_" + builtinTypes[a.member].name, schema: "pg_catalog",
			kind: kindArray, elem: a.member,
		}
	}
}

// typeInfoSQL reads what the decoder needs about types it does not know.
// The subtype of a multirange (PostgreSQL 14+) is read through to_jsonb so
// older servers, which have no rngmultitypid, do not fail.
const typeInfoSQL = `SELECT t.oid::text, t.typname::text, n.nspname::text, t.typtype::text,
       t.typlen::text, t.typelem::text, t.typbasetype::text, t.typrelid::text,
       COALESCE(r.rngsubtype, 0::oid)::text,
       COALESCE(CASE WHEN t.typtype = 'm' THEN
           (SELECT x.rngsubtype FROM pg_catalog.pg_range x
            WHERE (pg_catalog.to_jsonb(x) ->> 'rngmultitypid')::oid = t.oid) END, 0::oid)::text
FROM pg_catalog.pg_type t
JOIN pg_catalog.pg_namespace n ON n.oid = t.typnamespace
LEFT JOIN pg_catalog.pg_range r ON r.rngtypid = t.oid
WHERE t.oid IN (%s)`

const typeFieldsSQL = `SELECT a.attrelid::text, a.atttypid::text
FROM pg_catalog.pg_attribute a
WHERE a.attrelid IN (%s) AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY a.attrelid, a.attnum`

func oidList(oids []uint32) string {
	parts := make([]string, len(oids))
	for i, o := range oids {
		parts[i] = strconv.FormatUint(uint64(o), 10)
	}
	return strings.Join(parts, ",")
}

func parseOID(s *string) uint32 {
	if s == nil {
		return 0
	}
	v, _ := strconv.ParseUint(*s, 10, 32)
	return uint32(v)
}

// typeFromCatalog classifies a pg_type row the way the decoder needs it.
func typeFromCatalog(row []*string) *pgType {
	t := &pgType{
		oid:    parseOID(cell(row, 0)),
		name:   cellText(row, 1),
		schema: cellText(row, 2),
	}
	typtype := cellText(row, 3)
	typlen := cellText(row, 4)
	elem, base := parseOID(cell(row, 5)), parseOID(cell(row, 6))
	switch {
	case typtype == "e":
		t.kind = kindEnum
	case typtype == "p":
		t.kind = kindPseudo
	case typtype == "d" && base != 0:
		t.kind, t.elem = kindDomain, base
	case elem != 0 && typlen == "-1":
		t.kind, t.elem = kindArray, elem
	case typtype == "c":
		t.kind = kindComposite
	case typtype == "r":
		t.kind, t.elem = kindRange, parseOID(cell(row, 8))
	case typtype == "m":
		t.kind, t.elem = kindMultirange, parseOID(cell(row, 9))
	}
	return t
}

// resolveTypes reads from the catalog every type in oids the session does
// not know yet, with the types they are made of.
func (s *Session) resolveTypes(oids []uint32) error {
	if len(s.types) > 4096 {
		clear(s.types)
	}
	pending := s.unknownTypes(oids)
	for len(pending) > 0 {
		rows, err := s.queryText(fmt.Sprintf(typeInfoSQL, oidList(pending)))
		if err != nil {
			return err
		}
		var next []uint32
		relids := map[uint32]*pgType{}
		for _, row := range rows {
			t := typeFromCatalog(row)
			s.types[t.oid] = t
			if t.elem != 0 {
				next = append(next, t.elem)
			}
			if relid := parseOID(cell(row, 7)); t.kind == kindComposite && relid != 0 {
				relids[relid] = t
			}
		}
		if len(relids) > 0 {
			ids := make([]uint32, 0, len(relids))
			for id := range relids {
				ids = append(ids, id)
			}
			fields, err := s.queryText(fmt.Sprintf(typeFieldsSQL, oidList(ids)))
			if err != nil {
				return err
			}
			for _, f := range fields {
				if t := relids[parseOID(cell(f, 0))]; t != nil {
					field := parseOID(cell(f, 1))
					t.fields = append(t.fields, field)
					next = append(next, field)
				}
			}
		}
		// A type the catalog does not return stays unnamed, so the loop
		// ends.
		for _, oid := range pending {
			if s.types[oid] == nil {
				s.types[oid] = &pgType{oid: oid}
			}
		}
		pending = s.unknownTypes(next)
	}
	return nil
}

func (s *Session) unknownTypes(oids []uint32) []uint32 {
	var out []uint32
	seen := map[uint32]bool{}
	for _, oid := range oids {
		if oid != 0 && !seen[oid] && !s.types.known(oid) {
			seen[oid] = true
			out = append(out, oid)
		}
	}
	return out
}

// queryText runs a query without parameters through the simple protocol;
// its values come as text.
func (s *Session) queryText(sql string) ([][]*string, error) {
	results, err := s.conn.Exec(context.Background(), sql).ReadAll()
	if err != nil {
		return nil, s.mapErr(err)
	}
	var rows [][]*string
	for _, r := range results {
		rows = append(rows, textValues(r.Rows)...)
	}
	return rows, nil
}
