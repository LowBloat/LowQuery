package sqlite

import (
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// codeNames holds the (extended) result codes by name, as in the SQLite
// documentation.
var codeNames = map[int]string{
	int(sqlite3.ERROR):      "SQLITE_ERROR",
	int(sqlite3.INTERNAL):   "SQLITE_INTERNAL",
	int(sqlite3.PERM):       "SQLITE_PERM",
	int(sqlite3.ABORT):      "SQLITE_ABORT",
	int(sqlite3.BUSY):       "SQLITE_BUSY",
	int(sqlite3.LOCKED):     "SQLITE_LOCKED",
	int(sqlite3.NOMEM):      "SQLITE_NOMEM",
	int(sqlite3.READONLY):   "SQLITE_READONLY",
	int(sqlite3.INTERRUPT):  "SQLITE_INTERRUPT",
	int(sqlite3.IOERR):      "SQLITE_IOERR",
	int(sqlite3.CORRUPT):    "SQLITE_CORRUPT",
	int(sqlite3.NOTFOUND):   "SQLITE_NOTFOUND",
	int(sqlite3.FULL):       "SQLITE_FULL",
	int(sqlite3.CANTOPEN):   "SQLITE_CANTOPEN",
	int(sqlite3.PROTOCOL):   "SQLITE_PROTOCOL",
	int(sqlite3.EMPTY):      "SQLITE_EMPTY",
	int(sqlite3.SCHEMA):     "SQLITE_SCHEMA",
	int(sqlite3.TOOBIG):     "SQLITE_TOOBIG",
	int(sqlite3.CONSTRAINT): "SQLITE_CONSTRAINT",
	int(sqlite3.MISMATCH):   "SQLITE_MISMATCH",
	int(sqlite3.MISUSE):     "SQLITE_MISUSE",
	int(sqlite3.NOLFS):      "SQLITE_NOLFS",
	int(sqlite3.AUTH):       "SQLITE_AUTH",
	int(sqlite3.FORMAT):     "SQLITE_FORMAT",
	int(sqlite3.RANGE):      "SQLITE_RANGE",
	int(sqlite3.NOTADB):     "SQLITE_NOTADB",

	int(sqlite3.ERROR_MISSING_COLLSEQ):   "SQLITE_ERROR_MISSING_COLLSEQ",
	int(sqlite3.ERROR_RETRY):             "SQLITE_ERROR_RETRY",
	int(sqlite3.ERROR_SNAPSHOT):          "SQLITE_ERROR_SNAPSHOT",
	int(sqlite3.IOERR_READ):              "SQLITE_IOERR_READ",
	int(sqlite3.IOERR_SHORT_READ):        "SQLITE_IOERR_SHORT_READ",
	int(sqlite3.IOERR_WRITE):             "SQLITE_IOERR_WRITE",
	int(sqlite3.IOERR_FSYNC):             "SQLITE_IOERR_FSYNC",
	int(sqlite3.IOERR_DIR_FSYNC):         "SQLITE_IOERR_DIR_FSYNC",
	int(sqlite3.IOERR_TRUNCATE):          "SQLITE_IOERR_TRUNCATE",
	int(sqlite3.IOERR_FSTAT):             "SQLITE_IOERR_FSTAT",
	int(sqlite3.IOERR_UNLOCK):            "SQLITE_IOERR_UNLOCK",
	int(sqlite3.IOERR_RDLOCK):            "SQLITE_IOERR_RDLOCK",
	int(sqlite3.IOERR_DELETE):            "SQLITE_IOERR_DELETE",
	int(sqlite3.IOERR_BLOCKED):           "SQLITE_IOERR_BLOCKED",
	int(sqlite3.IOERR_NOMEM):             "SQLITE_IOERR_NOMEM",
	int(sqlite3.IOERR_ACCESS):            "SQLITE_IOERR_ACCESS",
	int(sqlite3.IOERR_CHECKRESERVEDLOCK): "SQLITE_IOERR_CHECKRESERVEDLOCK",
	int(sqlite3.IOERR_LOCK):              "SQLITE_IOERR_LOCK",
	int(sqlite3.IOERR_CLOSE):             "SQLITE_IOERR_CLOSE",
	int(sqlite3.IOERR_DIR_CLOSE):         "SQLITE_IOERR_DIR_CLOSE",
	int(sqlite3.IOERR_SHMOPEN):           "SQLITE_IOERR_SHMOPEN",
	int(sqlite3.IOERR_SHMSIZE):           "SQLITE_IOERR_SHMSIZE",
	int(sqlite3.IOERR_SHMLOCK):           "SQLITE_IOERR_SHMLOCK",
	int(sqlite3.IOERR_SHMMAP):            "SQLITE_IOERR_SHMMAP",
	int(sqlite3.IOERR_SEEK):              "SQLITE_IOERR_SEEK",
	int(sqlite3.IOERR_DELETE_NOENT):      "SQLITE_IOERR_DELETE_NOENT",
	int(sqlite3.IOERR_MMAP):              "SQLITE_IOERR_MMAP",
	int(sqlite3.IOERR_GETTEMPPATH):       "SQLITE_IOERR_GETTEMPPATH",
	int(sqlite3.IOERR_CONVPATH):          "SQLITE_IOERR_CONVPATH",
	int(sqlite3.IOERR_VNODE):             "SQLITE_IOERR_VNODE",
	int(sqlite3.IOERR_AUTH):              "SQLITE_IOERR_AUTH",
	int(sqlite3.IOERR_BEGIN_ATOMIC):      "SQLITE_IOERR_BEGIN_ATOMIC",
	int(sqlite3.IOERR_COMMIT_ATOMIC):     "SQLITE_IOERR_COMMIT_ATOMIC",
	int(sqlite3.IOERR_ROLLBACK_ATOMIC):   "SQLITE_IOERR_ROLLBACK_ATOMIC",
	int(sqlite3.IOERR_DATA):              "SQLITE_IOERR_DATA",
	int(sqlite3.IOERR_CORRUPTFS):         "SQLITE_IOERR_CORRUPTFS",
	int(sqlite3.LOCKED_SHAREDCACHE):      "SQLITE_LOCKED_SHAREDCACHE",
	int(sqlite3.LOCKED_VTAB):             "SQLITE_LOCKED_VTAB",
	int(sqlite3.BUSY_RECOVERY):           "SQLITE_BUSY_RECOVERY",
	int(sqlite3.BUSY_SNAPSHOT):           "SQLITE_BUSY_SNAPSHOT",
	int(sqlite3.BUSY_TIMEOUT):            "SQLITE_BUSY_TIMEOUT",
	int(sqlite3.CANTOPEN_NOTEMPDIR):      "SQLITE_CANTOPEN_NOTEMPDIR",
	int(sqlite3.CANTOPEN_ISDIR):          "SQLITE_CANTOPEN_ISDIR",
	int(sqlite3.CANTOPEN_FULLPATH):       "SQLITE_CANTOPEN_FULLPATH",
	int(sqlite3.CANTOPEN_CONVPATH):       "SQLITE_CANTOPEN_CONVPATH",
	int(sqlite3.CANTOPEN) | 5<<8:         "SQLITE_CANTOPEN_DIRTYWAL",
	int(sqlite3.CANTOPEN_SYMLINK):        "SQLITE_CANTOPEN_SYMLINK",
	int(sqlite3.CORRUPT_VTAB):            "SQLITE_CORRUPT_VTAB",
	int(sqlite3.CORRUPT_SEQUENCE):        "SQLITE_CORRUPT_SEQUENCE",
	int(sqlite3.CORRUPT_INDEX):           "SQLITE_CORRUPT_INDEX",
	int(sqlite3.READONLY_RECOVERY):       "SQLITE_READONLY_RECOVERY",
	int(sqlite3.READONLY_CANTLOCK):       "SQLITE_READONLY_CANTLOCK",
	int(sqlite3.READONLY_ROLLBACK):       "SQLITE_READONLY_ROLLBACK",
	int(sqlite3.READONLY_DBMOVED):        "SQLITE_READONLY_DBMOVED",
	int(sqlite3.READONLY_CANTINIT):       "SQLITE_READONLY_CANTINIT",
	int(sqlite3.READONLY_DIRECTORY):      "SQLITE_READONLY_DIRECTORY",
	int(sqlite3.ABORT_ROLLBACK):          "SQLITE_ABORT_ROLLBACK",
	int(sqlite3.CONSTRAINT_CHECK):        "SQLITE_CONSTRAINT_CHECK",
	int(sqlite3.CONSTRAINT_COMMITHOOK):   "SQLITE_CONSTRAINT_COMMITHOOK",
	int(sqlite3.CONSTRAINT_FOREIGNKEY):   "SQLITE_CONSTRAINT_FOREIGNKEY",
	int(sqlite3.CONSTRAINT_FUNCTION):     "SQLITE_CONSTRAINT_FUNCTION",
	int(sqlite3.CONSTRAINT_NOTNULL):      "SQLITE_CONSTRAINT_NOTNULL",
	int(sqlite3.CONSTRAINT_PRIMARYKEY):   "SQLITE_CONSTRAINT_PRIMARYKEY",
	int(sqlite3.CONSTRAINT_TRIGGER):      "SQLITE_CONSTRAINT_TRIGGER",
	int(sqlite3.CONSTRAINT_UNIQUE):       "SQLITE_CONSTRAINT_UNIQUE",
	int(sqlite3.CONSTRAINT_VTAB):         "SQLITE_CONSTRAINT_VTAB",
	int(sqlite3.CONSTRAINT_ROWID):        "SQLITE_CONSTRAINT_ROWID",
	int(sqlite3.CONSTRAINT_PINNED):       "SQLITE_CONSTRAINT_PINNED",
	int(sqlite3.CONSTRAINT_DATATYPE):     "SQLITE_CONSTRAINT_DATATYPE",
	int(sqlite3.AUTH_USER):               "SQLITE_AUTH_USER",
}

// codeName names an (extended) result code; unknown extended codes fall
// back to their primary code.
func codeName(code int) string {
	if name, ok := codeNames[code]; ok {
		return name
	}
	if name, ok := codeNames[code&0xff]; ok {
		return name
	}
	return "SQLITE_" + strconv.Itoa(code)
}

// errstr is sqlite3_errstr: the English text of a result code.
func errstr(code sqlite3.ExtendedErrorCode) string {
	return strings.TrimPrefix(code.Error(), "sqlite3: ")
}

// sqliteError builds the error for a result code and the message SQLite
// gave, or the text of the code when it gave none.
func sqliteError(code sqlite3.ExtendedErrorCode, msg string) *apperr.Error {
	if msg == "" {
		msg = errstr(code)
	}
	err := apperr.New(apperr.Database, msg)
	if code.Code() == sqlite3.INTERRUPT {
		err.Kind = apperr.Cancelled
		err.Message = "The statement was cancelled."
	}
	err.Code = codeName(int(code))
	return err
}

// mapError turns a driver error into an *apperr.Error. sql is the statement
// that was prepared: a syntax error's byte offset in it becomes a character
// position.
func mapError(err error, sql string) *apperr.Error {
	if err == nil {
		return nil
	}
	var app *apperr.Error
	if errors.As(err, &app) {
		return app
	}
	var se *sqlite3.Error
	if errors.As(err, &se) {
		code := se.ExtendedCode()
		// Error() is "sqlite3: <errstr>[: <message>][: <system error>]".
		msg := strings.TrimPrefix(strings.TrimPrefix(se.Error(), code.Error()), ": ")
		if sys := se.Unwrap(); sys != nil {
			msg = strings.TrimSuffix(strings.TrimSuffix(msg, sys.Error()), ": ")
		}
		out := sqliteError(code, msg)
		if rest := se.SQL(); sql != "" && rest != "" && strings.HasSuffix(sql, rest) {
			// SQLite reports a byte offset; the interface wants characters.
			pos := utf8.RuneCountInString(sql[:len(sql)-len(rest)])
			out.Position = &pos
		}
		return out
	}
	var code sqlite3.ExtendedErrorCode
	if errors.As(err, &code) {
		return sqliteError(code, "")
	}
	return apperr.New(apperr.Database, err.Error())
}

// connectionError is mapError for failures while connecting.
func connectionError(err error) *apperr.Error {
	out := *mapError(err, "")
	out.Kind = apperr.Connection
	return &out
}
