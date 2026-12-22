package mcp

// Statement checks for agents: one statement per call, read-only
// classification and the Redis command lists.
//
// The lexer only needs to know where strings, quoted names and comments
// start and end in each dialect, so a `;` or a keyword inside them is not
// mistaken for SQL. Whenever the dialect leaves room for doubt (MySQL with
// or without backslash escapes, an unterminated string) the text is refused
// instead of guessed.

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/drivers/oracle"
	"github.com/LowBloat/LowQuery/internal/drivers/redis"
	"github.com/LowBloat/LowQuery/internal/model"
)

type sqlDialect int

const (
	dPostgres sqlDialect = iota
	dOracle
	dMysql
	dSQLServer
	dSqlite
	dCassandra
	dClickHouse
)

func dialectOf(engine model.Engine) sqlDialect {
	switch engine {
	case model.Postgres:
		return dPostgres
	case model.Oracle:
		return dOracle
	case model.MySQL, model.MariaDB:
		return dMysql
	case model.SQLServer:
		return dSQLServer
	case model.Cassandra:
		return dCassandra
	case model.ClickHouse:
		return dClickHouse
	}
	// SQLite; Redis and MongoDB never reach the SQL lexer.
	return dSqlite
}

type tokKind int

const (
	// tWord is a keyword or unquoted name, uppercased.
	tWord tokKind = iota
	// tQuoted is a string literal or quoted name.
	tQuoted
	tNumber
	tPunct
	tSemi
	// tSlash is a line holding only `/` (SQL*Plus), Oracle only.
	tSlash
)

type tok struct {
	kind  tokKind
	word  string
	punct byte
}

func punct(c byte) tok { return tok{kind: tPunct, punct: c} }

type token struct {
	tok tok
	end int
}

// checked is one statement, ready to send.
type checked struct {
	// The statement without the trailing `;` or `/` line (PL/SQL and
	// routine bodies keep their final `;`).
	sql string
	// Tokens of the statement, once per way the dialect may read it.
	views [][]tok
}

func (c *checked) firstWord() string {
	if len(c.views) == 0 {
		return ""
	}
	return firstWord(c.views[0])
}

// firstWord is the first word, skipping opening parentheses; "" when the
// statement starts with something else.
func firstWord(toks []tok) string {
	for _, t := range toks {
		if t == punct('(') {
			continue
		}
		if t.kind == tWord {
			return t.word
		}
		return ""
	}
	return ""
}

func words(toks []tok) []string {
	out := []string{}
	for _, t := range toks {
		if t.kind == tWord {
			out = append(out, t.word)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Character classes (ASCII rules, as Rust's u8 methods)

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\x0c' || c == '\r'
}

func isASCIIAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }
func isASCIIAlnum(c byte) bool { return isASCIIAlpha(c) || isASCIIDigit(c) }
func isASCIIControl(c byte) bool {
	return c < 0x20 || c == 0x7f
}

func isUnicodeSpace(r rune) bool { return unicode.IsSpace(r) }

// upperASCII uppercases ASCII letters only.
func upperASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

func equalFoldASCII(a, b string) bool {
	return len(a) == len(b) && lowerASCII(a) == lowerASCII(b)
}

// ---------------------------------------------------------------------------
// Lexer

func isWordStart(c byte) bool {
	return isASCIIAlpha(c) || c == '_' || c >= 0x80
}

func isWordChar(c byte, d sqlDialect) bool {
	return isASCIIAlnum(c) ||
		c == '_' ||
		(c >= 0x80 && d != dClickHouse) ||
		(c == '$' && d != dSqlite && d != dCassandra) ||
		(c == '#' && (d == dOracle || d == dSQLServer))
}

const unterminated = "The text has an unterminated string, quoted name or comment."

var errUnterminated = errors.New(unterminated)

// skipQuoted skips a quoted run opened by b[i] == q. The quote doubled
// stands for itself; with backslash, `\` escapes the next character.
func skipQuoted(b []byte, i int, q byte, backslash bool) (int, error) {
	j := i + 1
	for j < len(b) {
		switch {
		case backslash && b[j] == '\\':
			j += 2
		case b[j] == q:
			if j+1 < len(b) && b[j+1] == q {
				j += 2
			} else {
				return j + 1, nil
			}
		default:
			j++
		}
	}
	return 0, errUnterminated
}

// skipQQuote skips Oracle q'[...]': i is at the opening `'`.
func skipQQuote(b []byte, i int) (int, error) {
	if i+1 >= len(b) {
		return 0, errUnterminated
	}
	open := b[i+1]
	var close byte
	switch {
	case open == '[':
		close = ']'
	case open == '{':
		close = '}'
	case open == '<':
		close = '>'
	case open == '(':
		close = ')'
	case isASCIISpace(open):
		return 0, errors.New("Invalid q'' quote delimiter.")
	default:
		close = open
	}
	for j := i + 2; j+1 < len(b); j++ {
		if b[j] == close && b[j+1] == '\'' {
			return j + 2, nil
		}
	}
	return 0, errUnterminated
}

// skipDollarQuote skips PostgreSQL $tag$...$tag$: ok is false when the `$`
// does not open one.
func skipDollarQuote(b []byte, i int) (end int, ok bool, err error) {
	j := i + 1
	if j >= len(b) || b[j] != '$' {
		if !(j < len(b) && isWordStart(b[j])) {
			return 0, false, nil
		}
		for j < len(b) && (isASCIIAlnum(b[j]) || b[j] == '_' || b[j] >= 0x80) {
			j++
		}
		if j >= len(b) || b[j] != '$' {
			return 0, false, nil
		}
	}
	tag := b[i : j+1]
	body := j + 1
	p := bytes.Index(b[body:], tag)
	if p < 0 {
		return 0, false, errUnterminated
	}
	return body + p + len(tag), true, nil
}

// skipDoubleDollar skips CQL $$...$$: i is at the first `$`, the next one is
// known to be `$`.
func skipDoubleDollar(b []byte, i int) (int, error) {
	p := bytes.Index(b[i+2:], []byte("$$"))
	if p < 0 {
		return 0, errUnterminated
	}
	return i + 2 + p + 2, nil
}

func skipBlockComment(b []byte, i int, nested bool) (int, error) {
	depth := 1
	j := i + 2
	for j+1 < len(b) {
		switch {
		case b[j] == '*' && b[j+1] == '/':
			depth--
			j += 2
			if depth == 0 {
				return j, nil
			}
		case nested && b[j] == '/' && b[j+1] == '*':
			depth++
			j += 2
		default:
			j++
		}
	}
	return 0, errUnterminated
}

// unicodeSpace is the length of the non-ASCII whitespace character at i, or
// 0 when there is none.
func unicodeSpace(sql string, i int) int {
	if sql[i] < 0x80 {
		return 0
	}
	r, n := utf8.DecodeRuneInString(sql[i:])
	if r != utf8.RuneError && unicode.IsSpace(r) {
		return n
	}
	return 0
}

// curlyClose is the quote that ends a run opened by the typographic quote at
// i, which ClickHouse reads as ' and " ("" when there is none).
func curlyClose(sql string, i int) string {
	switch {
	case strings.HasPrefix(sql[i:], "\u2018"):
		return "\u2019"
	case strings.HasPrefix(sql[i:], "\u201c"):
		return "\u201d"
	}
	return ""
}

func lineEnd(b []byte, i int) int {
	if p := bytes.IndexByte(b[i:], '\n'); p >= 0 {
		return i + p
	}
	return len(b)
}

func allASCIISpace(b []byte) bool {
	for _, c := range b {
		if !isASCIISpace(c) {
			return false
		}
	}
	return true
}

// slashAlone reports a `/` alone on its line (spaces aside).
func slashAlone(b []byte, i int) bool {
	start := bytes.LastIndexByte(b[:i], '\n') + 1
	end := lineEnd(b, i)
	return allASCIISpace(b[start:i]) && allASCIISpace(b[i+1:end])
}

func lex(sql string, d sqlDialect, backslash bool) ([]token, error) {
	b := []byte(sql)
	out := []token{}
	push := func(t tok, end int) { out = append(out, token{t, end}) }
	i := 0
	for i < len(b) {
		c := b[i]
		var next byte
		hasNext := i+1 < len(b)
		if hasNext {
			next = b[i+1]
		}
		switch {
		case isASCIISpace(c):
			i++
		case unicodeSpace(sql, i) > 0:
			// T-SQL reads U+00A0 and friends as spaces.
			i += unicodeSpace(sql, i)
		case c == '-' && hasNext && next == '-':
			// MySQL needs a space (or control character) after `--`: `1--1`
			// is arithmetic there.
			comment := d != dMysql || i+2 >= len(b) || isASCIISpace(b[i+2]) || isASCIIControl(b[i+2])
			if comment {
				i = lineEnd(b, i)
			} else {
				push(punct(c), i+1)
				i++
			}
		case (c == '#' && d == dMysql) || (c == '/' && hasNext && next == '/' && (d == dCassandra || d == dClickHouse)):
			i = lineEnd(b, i)
		case c == '#' && d == dClickHouse && (next == ' ' || next == '!'):
			i = lineEnd(b, i)
		case c == '/' && hasNext && next == '*':
			if d == dMysql && ((i+2 < len(b) && b[i+2] == '!') ||
				(i+3 < len(b) && b[i+2] == 'M' && b[i+3] == '!')) {
				return nil, errors.New("MySQL executable comments (/*! ... */) are not accepted; write the SQL plainly.")
			}
			var err error
			if i, err = skipBlockComment(b, i, d == dPostgres || d == dSQLServer || d == dClickHouse); err != nil {
				return nil, err
			}
		case c == '/' && d == dOracle && slashAlone(b, i):
			push(tok{kind: tSlash}, i+1)
			i++
		case c == '\'':
			var err error
			if i, err = skipQuoted(b, i, '\'', backslash); err != nil {
				return nil, err
			}
			push(tok{kind: tQuoted}, i)
		case c == '"':
			var err error
			if i, err = skipQuoted(b, i, '"', backslash && (d == dMysql || d == dClickHouse)); err != nil {
				return nil, err
			}
			push(tok{kind: tQuoted}, i)
		case c == '`' && (d == dMysql || d == dSqlite || d == dClickHouse):
			var err error
			if i, err = skipQuoted(b, i, '`', d == dClickHouse); err != nil {
				return nil, err
			}
			push(tok{kind: tQuoted}, i)
		case d == dClickHouse && c >= 0x80:
			// Bare names are ASCII there; curly quotes work as the straight
			// ones do, without escapes.
			_, n := utf8.DecodeRuneInString(sql[i:])
			if end := curlyClose(sql, i); end != "" {
				p := strings.Index(sql[i+n:], end)
				if p < 0 {
					return nil, errUnterminated
				}
				i += n + p + len(end)
				push(tok{kind: tQuoted}, i)
			} else {
				push(punct(c), i+n)
				i += n
			}
		case c == '[' && (d == dSQLServer || d == dSqlite):
			// `]]` stands for `]` inside the name.
			j := i + 1
		bracket:
			for {
				switch {
				case j >= len(b):
					return nil, errUnterminated
				case b[j] == ']' && j+1 < len(b) && b[j+1] == ']':
					j += 2
				case b[j] == ']':
					break bracket
				default:
					j++
				}
			}
			i = j + 1
			push(tok{kind: tQuoted}, i)
		case c == '$' && d == dCassandra:
			if hasNext && next == '$' {
				var err error
				if i, err = skipDoubleDollar(b, i); err != nil {
					return nil, err
				}
				push(tok{kind: tQuoted}, i)
			} else {
				i++
				push(punct(c), i)
			}
		case c == '$' && (d == dPostgres || d == dClickHouse):
			end, ok, err := skipDollarQuote(b, i)
			if err != nil {
				return nil, err
			}
			if ok {
				i = end
				push(tok{kind: tQuoted}, i)
			} else {
				i++
				push(punct(c), i)
			}
		case c == ';':
			i++
			push(tok{kind: tSemi}, i)
		case isASCIIDigit(c):
			// Letters right after a number start a new word, as PostgreSQL
			// before 15 reads `1into`.
			for i < len(b) && (isASCIIDigit(b[i]) || b[i] == '.') {
				i++
			}
			push(tok{kind: tNumber}, i)
		case isWordStart(c):
			start := i
			for i < len(b) {
				if b[i] >= 0x80 && d != dClickHouse {
					if unicodeSpace(sql, i) > 0 {
						break
					}
					_, n := utf8.DecodeRuneInString(sql[i:])
					i += n
				} else if isWordChar(b[i], d) {
					i++
				} else {
					break
				}
			}
			word := sql[start:i]
			if i < len(b) && b[i] == '\'' {
				upper := upperASCII(word)
				if d == dPostgres && upper == "E" {
					var err error
					if i, err = skipQuoted(b, i, '\'', true); err != nil {
						return nil, err
					}
					push(tok{kind: tQuoted}, i)
					continue
				}
				if d == dOracle && (upper == "Q" || upper == "NQ") {
					var err error
					if i, err = skipQQuote(b, i); err != nil {
						return nil, err
					}
					push(tok{kind: tQuoted}, i)
					continue
				}
			}
			push(tok{kind: tWord, word: upperASCII(word)}, i)
		default:
			i++
			push(punct(c), i)
		}
	}
	return out, nil
}

// isRoutine reports CREATE PROCEDURE, FUNCTION, TRIGGER... whose body may
// hold `;`.
func isRoutine(toks []token) bool {
	head := []string{}
	for n, t := range toks {
		if t.tok == punct('(') || n >= 16 {
			break
		}
		if t.tok.kind == tWord {
			head = append(head, t.tok.word)
		}
	}
	if len(head) == 0 || (head[0] != "CREATE" && head[0] != "ALTER") {
		return false
	}
	for _, w := range head[1:] {
		switch w {
		case "PROCEDURE", "PROC", "FUNCTION", "TRIGGER", "EVENT", "PACKAGE":
			return true
		}
	}
	return false
}

// isCQLBatchOpen reports a CQL BEGIN [UNLOGGED|COUNTER] BATCH whose APPLY
// BATCH has not come yet: the `;` between its statements do not end it.
func isCQLBatchOpen(group []token) bool {
	w := []string{}
	for _, t := range group {
		if t.tok.kind == tWord {
			w = append(w, t.tok.word)
		}
	}
	at := func(i int) string {
		if i < len(w) {
			return w[i]
		}
		return ""
	}
	opens := at(0) == "BEGIN" && (at(1) == "BATCH" ||
		((at(1) == "UNLOGGED" || at(1) == "COUNTER") && at(2) == "BATCH"))
	if !opens {
		return false
	}
	prev := ""
	for _, word := range w {
		if prev == "APPLY" && word == "BATCH" {
			return false
		}
		prev = word
	}
	return true
}

// splitOne splits toks and keeps the only statement, with the byte offset
// where it ends.
func splitOne(toks []token, sql string, d sqlDialect) ([]tok, int, error) {
	// CQL function bodies are $$...$$ strings, so only batches span `;`.
	// ClickHouse functions are one expression.
	var block bool
	switch d {
	case dOracle:
		block = oracle.IsPLSQL(sql)
	case dCassandra, dClickHouse:
		block = false
	default:
		block = isRoutine(toks)
	}
	groups := [][]token{{}}
	for _, t := range toks {
		last := groups[len(groups)-1]
		inBatch := d == dCassandra && t.tok.kind == tSemi && isCQLBatchOpen(last)
		separator := t.tok.kind == tSlash || (t.tok.kind == tSemi && !block && !inBatch)
		if separator {
			groups = append(groups, []token{})
		} else {
			groups[len(groups)-1] = append(last, t)
		}
	}
	kept := [][]token{}
	for _, g := range groups {
		if len(g) > 0 {
			kept = append(kept, g)
		}
	}
	switch len(kept) {
	case 0:
		return nil, 0, errors.New("Nothing to run.")
	case 1:
		g := kept[0]
		out := make([]tok, len(g))
		for i, t := range g {
			out[i] = t.tok
		}
		return out, g[len(g)-1].end, nil
	default:
		return nil, 0, fmt.Errorf("Send one statement per call; this text has %d statements.", len(kept))
	}
}

// oneStatement checks that sql is exactly one statement for engine.
func oneStatement(sql string, engine model.Engine) (*checked, error) {
	d := dialectOf(engine)
	// MySQL reads \' as an escape unless NO_BACKSLASH_ESCAPES is set: the
	// text must be one statement both ways.
	modes := []bool{false}
	switch d {
	case dMysql:
		modes = []bool{true, false}
	case dClickHouse:
		modes = []bool{true}
	}
	views := [][]tok{}
	cut := 0
	for _, backslash := range modes {
		lexed, err := lex(sql, d, backslash)
		if err != nil {
			return nil, err
		}
		toks, end, err := splitOne(lexed, sql, d)
		if err != nil {
			return nil, err
		}
		cut = max(cut, end)
		views = append(views, toks)
	}
	return &checked{sql: strings.TrimSpace(sql[:cut]), views: views}, nil
}

// ---------------------------------------------------------------------------
// Read-only classifier

// writeWords change data or run other statements and are refused anywhere
// in a read statement (data-changing CTEs, T-SQL batches without `;`,
// functions with side effects).
var writeWords = []string{
	"INSERT",
	"UPDATE",
	"DELETE",
	"MERGE",
	"UPSERT",
	"TRUNCATE",
	"DROP",
	"ALTER",
	"CREATE",
	"GRANT",
	"REVOKE",
	"INTO",
	// PostgreSQL functions that act outside the transaction or change state.
	"SET_CONFIG",
	"NEXTVAL",
	"SETVAL",
	"PG_TERMINATE_BACKEND",
	"PG_CANCEL_BACKEND",
	"PG_RELOAD_CONF",
	"PG_ROTATE_LOGFILE",
	"PG_SWITCH_WAL",
	"PG_CREATE_RESTORE_POINT",
	"PG_PROMOTE",
	"PG_LOGICAL_EMIT_MESSAGE",
	"PG_FILE_WRITE",
	"PG_FILE_RENAME",
	"PG_FILE_UNLINK",
	"LO_IMPORT",
	"LO_EXPORT",
	"LO_UNLINK",
	"LO_CREATE",
	"LO_CREAT",
	"LO_FROM_BYTEA",
	"LO_PUT",
	"DBLINK",
	"DBLINK_EXEC",
	"DBLINK_CONNECT",
	// Session-level locks outlive the rolled-back transaction.
	"PG_ADVISORY_LOCK",
	"PG_ADVISORY_LOCK_SHARED",
	"PG_TRY_ADVISORY_LOCK",
	"PG_TRY_ADVISORY_LOCK_SHARED",
	"GET_LOCK",
	// SQLite
	"LOAD_EXTENSION",
}

// tsqlWords: T-SQL runs every statement of a batch, `;` or not.
var tsqlWords = []string{
	"EXEC",
	"EXECUTE",
	"BEGIN",
	"COMMIT",
	"ROLLBACK",
	"SAVE",
	"DECLARE",
	"SET",
	"USE",
	"DBCC",
	"KILL",
	"SHUTDOWN",
	"BACKUP",
	"RESTORE",
	"BULK",
	"DENY",
	"WAITFOR",
	"RECONFIGURE",
	"CHECKPOINT",
	"REVERT",
	"SETUSER",
	"OPENQUERY",
	"OPENROWSET",
	"OPENDATASOURCE",
}

// readPragmas only report.
var readPragmas = []string{
	"APPLICATION_ID",
	"AUTO_VACUUM",
	"AUTOMATIC_INDEX",
	"BUSY_TIMEOUT",
	"CACHE_SIZE",
	"CACHE_SPILL",
	"CELL_SIZE_CHECK",
	"COLLATION_LIST",
	"COMPILE_OPTIONS",
	"DATA_VERSION",
	"DATABASE_LIST",
	"DEFER_FOREIGN_KEYS",
	"ENCODING",
	"FOREIGN_KEYS",
	"FREELIST_COUNT",
	"FUNCTION_LIST",
	"JOURNAL_MODE",
	"JOURNAL_SIZE_LIMIT",
	"LEGACY_ALTER_TABLE",
	"LOCKING_MODE",
	"MAX_PAGE_COUNT",
	"MMAP_SIZE",
	"MODULE_LIST",
	"PAGE_COUNT",
	"PAGE_SIZE",
	"PRAGMA_LIST",
	"QUERY_ONLY",
	"RECURSIVE_TRIGGERS",
	"SCHEMA_VERSION",
	"SECURE_DELETE",
	"SYNCHRONOUS",
	"TEMP_STORE",
	"TRUSTED_SCHEMA",
	"USER_VERSION",
	"WAL_AUTOCHECKPOINT",
}

// argPragmas take a table or index name and only report.
var argPragmas = []string{
	"TABLE_INFO",
	"TABLE_XINFO",
	"TABLE_LIST",
	"INDEX_LIST",
	"INDEX_INFO",
	"INDEX_XINFO",
	"FOREIGN_KEY_LIST",
	"FOREIGN_KEY_CHECK",
	"INTEGRITY_CHECK",
	"QUICK_CHECK",
}

func checkPragma(toks []tok) error {
	if slices.Contains(toks, punct('=')) {
		return errors.New("PRAGMA with = changes a setting.")
	}
	// PRAGMA [schema.]name [(argument)]
	rest := toks[1:]
	if len(rest) > 1 && rest[1] == punct('.') {
		rest = rest[2:]
	}
	if len(rest) == 0 || rest[0].kind != tWord {
		return errors.New("Name the PRAGMA to read.")
	}
	name := rest[0].word
	hasArg := len(rest) > 1
	if slices.Contains(argPragmas, name) || (!hasArg && slices.Contains(readPragmas, name)) {
		return nil
	}
	return fmt.Errorf("PRAGMA %s is not one of the PRAGMAs that only read.", name)
}

// checkCQLView: CQL reads are SELECT and LIST only. LIST (ROLES, USERS,
// PERMISSIONS) only reports, so its permission names (CREATE, ALTER,
// DROP...) are not scanned.
func checkCQLView(first string, toks []tok) error {
	switch first {
	case "LIST":
		return nil
	case "SELECT":
		for _, w := range words(toks) {
			if slices.Contains(writeWords, w) {
				return fmt.Errorf("%s is not allowed in a read statement.", w)
			}
		}
		return nil
	case "DESCRIBE", "DESC":
		return errors.New("DESCRIBE is a cqlsh command, not CQL; use the schema, table and search tools instead.")
	case "WITH", "EXPLAIN":
		return fmt.Errorf("%s does not exist in CQL; send a SELECT.", first)
	}
	return fmt.Errorf("%s is not a read statement; CQL reads are SELECT and LIST.", first)
}

// checkClickHouseView: the server itself refuses writes on read-only
// connections (readonly = 1), so this only has to keep out what still acts:
// WITH ... INSERT, INTO OUTFILE, EXPLAIN ANALYZE (which runs the statement)
// and the function that takes the next number of a series. SHOW and EXISTS
// only report, so SHOW CREATE TABLE is fine.
func checkClickHouseView(first string, toks []tok) error {
	ws := words(toks)
	switch first {
	case "SHOW", "EXISTS":
	case "SELECT", "WITH", "FROM", "DESCRIBE", "DESC", "EXPLAIN":
		if first == "EXPLAIN" && len(ws) > 1 && ws[1] == "ANALYZE" {
			return errors.New("EXPLAIN ANALYZE runs the statement; use the explain tool for the plan.")
		}
		for _, w := range ws {
			switch w {
			case "INSERT", "GENERATESERIALID":
				return fmt.Errorf("%s is not allowed in a read statement.", w)
			}
		}
	default:
		return fmt.Errorf("%s is not a read statement.", first)
	}
	if slices.Contains(ws, "OUTFILE") {
		return errors.New("INTO OUTFILE is not allowed in a read statement.")
	}
	return nil
}

func checkView(toks []tok, engine model.Engine) error {
	first := firstWord(toks)
	if first == "" {
		return errors.New("The statement must start with a keyword such as SELECT.")
	}
	if engine == model.Cassandra {
		return checkCQLView(first, toks)
	}
	if engine == model.ClickHouse {
		return checkClickHouseView(first, toks)
	}
	allowed := false
	switch first {
	case "SELECT", "WITH", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "VALUES", "TABLE":
		allowed = true
	case "PRAGMA":
		allowed = engine == model.SQLite
	}
	if !allowed {
		return fmt.Errorf("%s is not a read statement.", first)
	}
	ws := words(toks)
	if (first == "EXPLAIN" || first == "DESCRIBE" || first == "DESC") &&
		(engine == model.Postgres || engine == model.MySQL || engine == model.MariaDB) &&
		(slices.Contains(ws, "ANALYZE") || slices.Contains(ws, "ANALYSE")) {
		return errors.New("EXPLAIN ANALYZE runs the statement; use the explain tool for the plan.")
	}
	if first == "PRAGMA" {
		return checkPragma(toks)
	}
	prev, prev2 := "", ""
	for _, w := range ws {
		// NEXT VALUE FOR (SQL Server, MariaDB) advances a sequence, which no
		// rollback undoes.
		if w == "FOR" && prev == "VALUE" && prev2 == "NEXT" {
			return errors.New("NEXT VALUE FOR is not allowed in a read statement.")
		}
		// SELECT ... FOR UPDATE / FOR NO KEY UPDATE only lock, and the lock
		// ends with the rolled-back transaction.
		locking := w == "UPDATE" && (prev == "FOR" || prev == "KEY")
		refused := slices.Contains(writeWords, w) ||
			(engine == model.SQLServer && slices.Contains(tsqlWords, w))
		if refused && !locking {
			return fmt.Errorf("%s is not allowed in a read statement.", w)
		}
		prev2 = prev
		prev = w
	}
	return nil
}

// checkRead accepts SELECT, WITH, SHOW, DESCRIBE, EXPLAIN (without
// ANALYZE), VALUES, TABLE and reading PRAGMAs (CQL: SELECT and LIST;
// ClickHouse: also FROM and EXISTS); the error says why the text is not a
// read.
func checkRead(stmt *checked, engine model.Engine) error {
	for _, v := range stmt.views {
		if err := checkView(v, engine); err != nil {
			return err
		}
	}
	return nil
}

// checkWrite checks execute statements: no transaction control, since each
// call commits on its own.
func checkWrite(stmt *checked, engine model.Engine) error {
	const message = "Transaction control is not available to agents: each execute call commits on its own."
	for _, toks := range stmt.views {
		ws := words(toks)
		first, second := "", ""
		if len(ws) > 0 {
			first = ws[0]
		}
		if len(ws) > 1 {
			second = ws[1]
		}
		control := false
		switch {
		// BEGIN [UNLOGGED|COUNTER] BATCH is one statement, not a
		// transaction; Accord (Cassandra 5.1+) uses BEGIN TRANSACTION.
		case first == "BEGIN" && engine == model.Cassandra:
			control = second == "TRANSACTION" || second == "TRAN"
		// CQL has no savepoints; USE would change the session's keyspace for
		// later calls.
		case first == "USE" && engine == model.Cassandra:
			return errors.New("USE changes the session keyspace; qualify names as keyspace.table instead.")
		case first == "USE" && engine == model.ClickHouse:
			return errors.New("USE changes the session database; qualify names as database.table instead.")
		case first == "BEGIN":
			switch engine {
			case model.Oracle:
				control = false
			case model.SQLServer:
				control = second == "TRAN" || second == "TRANSACTION" || second == "DISTRIBUTED"
			default:
				control = true
			}
		case first == "START":
			control = second == "TRANSACTION"
		case first == "COMMIT" || first == "ROLLBACK" || first == "SAVEPOINT" ||
			first == "RELEASE" || first == "ABORT" || first == "XA":
			control = true
		case first == "END":
			control = engine == model.Postgres || engine == model.SQLite
		case first == "SAVE":
			control = engine == model.SQLServer
		case first == "LOCK":
			control = engine == model.MySQL || engine == model.MariaDB
		case first == "SET":
			control = slices.Contains(ws, "AUTOCOMMIT") || slices.Contains(ws, "IMPLICIT_TRANSACTIONS")
		}
		if control {
			return errors.New(message)
		}
	}
	return nil
}

// checkExplain: explain takes the statement itself; the engine's EXPLAIN is
// added.
func checkExplain(stmt *checked) error {
	switch stmt.firstWord() {
	case "EXPLAIN", "DESCRIBE", "DESC", "ANALYZE", "ANALYSE":
		return errors.New("Pass the statement itself; explain adds EXPLAIN and never runs it.")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Redis

// redisBlocked are commands agents never send: they change the session for
// later calls or take over the connection.
var redisBlocked = []string{
	"MULTI",
	"EXEC",
	"DISCARD",
	"WATCH",
	"UNWATCH",
	"SELECT",
	"SWAPDB",
	"AUTH",
	"HELLO",
	"QUIT",
	"RESET",
	"CLIENT",
	"MONITOR",
	"SUBSCRIBE",
	"PSUBSCRIBE",
	"SSUBSCRIBE",
	"UNSUBSCRIBE",
	"PUNSUBSCRIBE",
	"SUNSUBSCRIBE",
	"SYNC",
	"PSYNC",
	"SHUTDOWN",
	"DEBUG",
	"REPLICAOF",
	"SLAVEOF",
	"FAILOVER",
}

// redisRead are commands that only read.
var redisRead = []string{
	"GET",
	"MGET",
	"STRLEN",
	"GETRANGE",
	"SUBSTR",
	"LCS",
	"GETBIT",
	"BITCOUNT",
	"BITPOS",
	"BITFIELD_RO",
	"EXISTS",
	"TYPE",
	"TTL",
	"PTTL",
	"EXPIRETIME",
	"PEXPIRETIME",
	"RANDOMKEY",
	"SCAN",
	"HSCAN",
	"SSCAN",
	"ZSCAN",
	"HGET",
	"HMGET",
	"HGETALL",
	"HKEYS",
	"HVALS",
	"HLEN",
	"HEXISTS",
	"HSTRLEN",
	"HRANDFIELD",
	"LRANGE",
	"LLEN",
	"LINDEX",
	"LPOS",
	"SMEMBERS",
	"SISMEMBER",
	"SMISMEMBER",
	"SCARD",
	"SRANDMEMBER",
	"SINTER",
	"SINTERCARD",
	"SUNION",
	"SDIFF",
	"ZRANGE",
	"ZRANGEBYSCORE",
	"ZRANGEBYLEX",
	"ZREVRANGE",
	"ZREVRANGEBYSCORE",
	"ZREVRANGEBYLEX",
	"ZSCORE",
	"ZMSCORE",
	"ZCARD",
	"ZCOUNT",
	"ZLEXCOUNT",
	"ZRANK",
	"ZREVRANK",
	"ZRANDMEMBER",
	"ZINTER",
	"ZINTERCARD",
	"ZUNION",
	"ZDIFF",
	"XRANGE",
	"XREVRANGE",
	"XLEN",
	"XPENDING",
	"PFCOUNT",
	"GEOPOS",
	"GEODIST",
	"GEOHASH",
	"GEOSEARCH",
	"GEORADIUS_RO",
	"GEORADIUSBYMEMBER_RO",
	"SORT_RO",
	"INFO",
	"DBSIZE",
	"LASTSAVE",
	"PING",
	"ECHO",
	"TIME",
}

// redisReadSub are read commands with a subcommand.
var redisReadSub = map[string][]string{
	"MEMORY": {"USAGE", "STATS", "DOCTOR"},
	"OBJECT": {"ENCODING", "FREQ", "IDLETIME", "REFCOUNT"},
	"XINFO":  {"STREAM", "GROUPS", "CONSUMERS"},
}

// checkRedis checks one redis-cli command; write lifts the read allowlist.
func checkRedis(text string, write bool) error {
	text = strings.TrimSpace(text)
	if strings.ContainsAny(text, "\n\r") {
		return errors.New(`Send one Redis command per call, on one line (write \n inside double quotes).`)
	}
	args, err := redis.SplitArgs(text)
	if err != nil {
		return errors.New(apperr.From(err).Message)
	}
	if len(args) == 0 {
		return errors.New("Enter a Redis command.")
	}
	name := upperASCII(strings.ToValidUTF8(string(args[0]), "�"))
	if slices.Contains(redisBlocked, name) {
		return fmt.Errorf("%s is not available to agents.", name)
	}
	if write {
		return nil
	}
	if name == "KEYS" {
		return errors.New("KEYS blocks the server while it walks every key; use SCAN 0 MATCH pattern COUNT 100.")
	}
	if slices.Contains(redisRead, name) {
		return nil
	}
	if subs, ok := redisReadSub[name]; ok {
		sub := ""
		if len(args) > 1 {
			sub = upperASCII(strings.ToValidUTF8(string(args[1]), "�"))
		}
		if slices.Contains(subs, sub) {
			return nil
		}
		return fmt.Errorf("%s %s is not a read command.", name, sub)
	}
	return fmt.Errorf("%s is not a read command.", name)
}

// checkMongo checks one mongosh command: query (write false) accepts only
// commands that read.
func checkMongo(text string, write bool) error {
	read, err := mongodb.Classify(text)
	if err != nil {
		return err
	}
	if !write && !read {
		return errors.New("The command changes data or is not known to only read.")
	}
	return nil
}
