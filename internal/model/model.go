// Package model holds the types shared with the interface. Their JSON shape
// is the contract with src/lib/api.ts: camelCase fields, nullable values as
// null.
package model

import "encoding/json"

type Engine string

const (
	Postgres   Engine = "postgres"
	Oracle     Engine = "oracle"
	MySQL      Engine = "mysql"
	MariaDB    Engine = "mariadb"
	SQLServer  Engine = "sqlserver"
	SQLite     Engine = "sqlite"
	Redis      Engine = "redis"
	Cassandra  Engine = "cassandra"
	MongoDB    Engine = "mongodb"
	ClickHouse Engine = "clickhouse"
)

// SslMode holds the libpq `sslmode` values that make sense for a desktop
// client: disable, prefer, require, verify-full.
type SslMode string

const (
	SslDisable    SslMode = "disable"
	SslPrefer     SslMode = "prefer"
	SslRequire    SslMode = "require"
	SslVerifyFull SslMode = "verify-full"
)

// OracleConnectType says how the Oracle address is built: service
// (host:port/service_name), sid, tns (alias from tnsnames.ora) or custom
// (full descriptor or Easy Connect Plus string).
type OracleConnectType string

const (
	OracleService OracleConnectType = "service"
	OracleSID     OracleConnectType = "sid"
	OracleTNS     OracleConnectType = "tns"
	OracleCustom  OracleConnectType = "custom"
)

// OraclePrivilege: none, sysdba, sysoper, sysbackup, sysdg, syskm, sysrac,
// sysasm.
type OraclePrivilege string

// AiAccess is what AI agents connected through the MCP server may do with a
// connection: off (not listed), read (read-only queries) or write.
type AiAccess string

// ConnectionProfile is a saved connection. The password is never part of the
// profile: it lives in the OS credential store when SavePassword is on.
type ConnectionProfile struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Engine Engine `json:"engine"`
	// Identification color (for example, red for production).
	Color *string `json:"color"`
	Host  string  `json:"host"`
	Port  uint16  `json:"port"`
	// PostgreSQL, MySQL, SQL Server: database. Oracle: service name or SID.
	// SQLite: path of the database file. Redis: logical database index.
	// Cassandra: default keyspace (optional). MongoDB: database to start in
	// (test when empty). ClickHouse: database to start in (optional).
	Database          string            `json:"database"`
	User              string            `json:"user"`
	SavePassword      bool              `json:"savePassword"`
	SslMode           SslMode           `json:"sslMode"`
	OracleConnectType OracleConnectType `json:"oracleConnectType"`
	// Oracle (custom): descriptor or Easy Connect string. MongoDB:
	// connection string (mongodb:// or mongodb+srv://); empty means host and
	// port.
	ConnectString string `json:"connectString"`
	// Alias looked up in tnsnames.ora when OracleConnectType is tns.
	TnsAlias string `json:"tnsAlias"`
	// Directory with tnsnames.ora / sqlnet.ora (TNS_ADMIN). Null means
	// automatic discovery.
	ConfigDir       *string         `json:"configDir"`
	OraclePrivilege OraclePrivilege `json:"oraclePrivilege"`
	// SQL Server named instance (resolved through the SQL Browser service).
	Instance string `json:"instance"`
	// SQL Server: sign in with the current Windows account.
	WindowsAuth bool `json:"windowsAuth"`
	// SQLite: create the file when it does not exist.
	CreateFile bool `json:"createFile"`
	// Cassandra: local datacenter; empty means every node.
	Datacenter string `json:"datacenter"`
	// MongoDB: database that holds the user (admin when empty).
	AuthSource string   `json:"authSource"`
	AiAccess   AiAccess `json:"aiAccess"`
}

// DefaultProfile is what a missing field in connections.json falls back to.
func DefaultProfile() ConnectionProfile {
	return ConnectionProfile{
		Engine:            Postgres,
		Host:              "localhost",
		Port:              5432,
		SavePassword:      true,
		SslMode:           SslPrefer,
		OracleConnectType: OracleService,
		OraclePrivilege:   "none",
		AiAccess:          "off",
	}
}

// UnmarshalJSON fills fields the JSON leaves out with their defaults, so
// older connections.json files keep loading.
func (p *ConnectionProfile) UnmarshalJSON(data []byte) error {
	type plain ConnectionProfile
	out := plain(DefaultProfile())
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	*p = ConnectionProfile(out)
	return nil
}

type SessionInfo struct {
	SessionID     string  `json:"sessionId"`
	ProfileID     string  `json:"profileId"`
	Engine        Engine  `json:"engine"`
	ServerVersion string  `json:"serverVersion"`
	CurrentUser   *string `json:"currentUser"`
	CurrentSchema *string `json:"currentSchema"`
	Autocommit    bool    `json:"autocommit"`
}

// ValueKind is the column category the grid uses for alignment and
// formatting.
type ValueKind string

const (
	KindNumber   ValueKind = "number"
	KindText     ValueKind = "text"
	KindBool     ValueKind = "bool"
	KindTemporal ValueKind = "temporal"
	KindBinary   ValueKind = "binary"
	KindJSON     ValueKind = "json"
	KindOther    ValueKind = "other"
)

type ColumnInfo struct {
	Name string `json:"name"`
	// Type name as the database describes it (int4, VARCHAR2(30)...).
	TypeName string    `json:"typeName"`
	Kind     ValueKind `json:"kind"`
}

type ExecRequest struct {
	SQL string `json:"sql"`
	// 0 = no limit.
	MaxRows int `json:"maxRows"`
}

// Row is one result row; nil is SQL NULL. Values arrive as text already
// formatted by the driver, so NUMERIC and date precision never depend on
// JavaScript numbers.
type Row = []*string

// ExecResult is the result of one statement.
type ExecResult struct {
	// Nil for statements that return no rows.
	Columns       []ColumnInfo `json:"columns"`
	Rows          []Row        `json:"rows"`
	Truncated     bool         `json:"truncated"`
	RowsAffected  *uint64      `json:"rowsAffected"`
	ElapsedMs     uint64       `json:"elapsedMs"`
	Notices       []string     `json:"notices"`
	InTransaction bool         `json:"inTransaction"`
	// Set when the rows come from one table with its key in the result, so
	// the grid can edit them.
	Editable *EditTarget `json:"editable"`
	// Why a row-returning result cannot be edited (shown in the grid).
	ReadOnlyReason *string `json:"readOnlyReason"`
}

// Normalize turns nil lists the interface expects as arrays into empty ones.
func (r *ExecResult) Normalize() {
	if r.Rows == nil {
		r.Rows = []Row{}
	}
	if r.Notices == nil {
		r.Notices = []string{}
	}
}

// EditTarget is the table behind an editable result.
type EditTarget struct {
	Schema *string `json:"schema"`
	Table  string  `json:"table"`
	// One entry per result column: the table column it shows, or nil for
	// expressions, which stay read-only.
	Columns []*EditColumn `json:"columns"`
	// Result column indexes that form the table's primary (or unique) key.
	Key []int `json:"key"`
}

type EditColumn struct {
	Name string `json:"name"`
	// Type as the engine names it in DDL, used to convert the text value.
	TypeName string `json:"typeName"`
}

// CellValue is a value for one result column.
type CellValue struct {
	Column int     `json:"column"`
	Value  *string `json:"value"`
}

// RowChange is one pending change from the grid: op is update, delete or
// insert. Key holds the original values of the key columns, in the order of
// EditTarget.Key.
type RowChange struct {
	Op     string      `json:"op"`
	Key    []*string   `json:"key,omitempty"`
	Values []CellValue `json:"values,omitempty"`
}

const (
	OpUpdate = "update"
	OpDelete = "delete"
	OpInsert = "insert"
)

type ApplyRequest struct {
	Target  EditTarget  `json:"target"`
	Changes []RowChange `json:"changes"`
}

type ApplyResult struct {
	Updated       uint64 `json:"updated"`
	Deleted       uint64 `json:"deleted"`
	Inserted      uint64 `json:"inserted"`
	ElapsedMs     uint64 `json:"elapsedMs"`
	InTransaction bool   `json:"inTransaction"`
}

type DbObject struct {
	Name string `json:"name"`
	// table, view, matview, foreign, sequence, function, procedure, package,
	// type, synonym.
	Kind string `json:"kind"`
}

type DbColumn struct {
	Name       string `json:"name"`
	TypeName   string `json:"typeName"`
	Nullable   bool   `json:"nullable"`
	PrimaryKey bool   `json:"primaryKey"`
	// Default as an SQL expression, as the table definition writes it.
	DefaultValue *string `json:"defaultValue"`
	// Cassandra: partition, clustering, static or regular. Nil elsewhere.
	KeyRole *string `json:"keyRole"`
}

type ServerInfo struct {
	ServerVersion string `json:"serverVersion"`
}

type TxState struct {
	Autocommit    bool `json:"autocommit"`
	InTransaction bool `json:"inTransaction"`
}

// Str returns a pointer to s, for nullable text fields.
func Str(s string) *string { return &s }
