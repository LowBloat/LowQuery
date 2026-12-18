package mongodb

// The commands of the editor, written as in mongosh:
//
//	show dbs | show collections | show users | show roles
//	use <database>
//	db.<collection>.<method>(<arguments>)[.<cursor method>(...)]...
//	db.getCollection("<name>").<method>(...)
//	db.getSiblingDB("<database>").<collection>.<method>(...)
//	db.<method>(...)                      (runCommand, createCollection...)
//
// This is not JavaScript: there are no variables, functions or loops. The
// arguments are values (literal.go).

import (
	"errors"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type stmtKind int

const (
	stShow stmtKind = iota
	stUse
	// A method of the database: db.runCommand(...).
	stDatabase
	// A method of a collection: db.orders.find(...).
	stCollection
)

// call is a method call in the chain.
type call struct {
	name string
	args []any
	// Byte offset of the name in the statement.
	pos int
}

func (c call) arg(i int) any {
	if i < len(c.args) {
		return c.args[i]
	}
	return nil
}

type statement struct {
	kind stmtKind
	// show: what to list; use: the database.
	word string
	// The database of getSiblingDB, or "" for the session's.
	db   string
	coll string
	// The method of the database or collection.
	method call
	// Cursor methods after it: .sort(...).limit(...).
	chain []call
}

// segment is one step after db: a property (.orders, ["orders"]) or a call.
type segment struct {
	name   string
	isCall bool
	args   []any
	pos    int
}

const usage = "Write a mongosh command, such as db.orders.find({status: \"open\"}), show collections or use shop."

// parseStatement reads one command.
func parseStatement(text string) (*statement, error) {
	l := &lexer{src: text}
	l.skip()
	start := l.pos
	word := l.ident()
	var st *statement
	switch word {
	case "show":
		what := strings.ToLower(l.ident())
		switch what {
		case "dbs", "databases":
			what = "dbs"
		case "collections", "tables":
			what = "collections"
		case "users", "roles":
		case "":
			return nil, l.fail("Show what? show dbs, show collections, show users or show roles.")
		default:
			return nil, l.failAt(start, "show %s is not supported; use show dbs, show collections, show users or show roles.", what)
		}
		st = &statement{kind: stShow, word: what}
	case "use":
		l.skip()
		end := l.pos
		for end < len(l.src) && l.src[end] != ';' && l.src[end] != '\n' && l.src[end] != '\r' {
			end++
		}
		name := strings.TrimSpace(l.src[l.pos:end])
		if name == "" {
			return nil, l.fail("Use which database?")
		}
		name = strings.Trim(name, `"'`)
		l.pos = end
		st = &statement{kind: stUse, word: name}
	case "db":
		var err error
		if st, err = l.chain(); err != nil {
			return nil, err
		}
	case "":
		if l.eof() {
			return nil, nil
		}
		return nil, l.fail("%s", usage)
	default:
		return nil, l.failAt(start, "%s", usage)
	}
	l.accept(';')
	l.skip()
	if !l.eof() {
		return nil, l.fail("Unexpected text after the command. Run one command at a time.")
	}
	return st, nil
}

// chain reads what follows db and works out what it calls.
func (l *lexer) chain() (*statement, error) {
	var segs []segment
	for {
		l.skip()
		switch {
		case l.peek() == '.':
			l.pos++
			l.skip()
			pos := l.pos
			name := l.ident()
			if name == "" {
				return nil, l.fail("Expected a name after the dot.")
			}
			seg := segment{name: name, pos: pos}
			l.skip()
			if l.peek() == '(' {
				args, err := l.arguments()
				if err != nil {
					return nil, err
				}
				seg.isCall = true
				seg.args = args
			}
			segs = append(segs, seg)
		case l.peek() == '[':
			pos := l.pos
			l.pos++
			l.skip()
			if c := l.peek(); c != '"' && c != '\'' && c != '`' {
				return nil, l.fail("Expected a quoted collection name.")
			}
			name, err := l.stringLit()
			if err != nil {
				return nil, err
			}
			if err := l.expect(']', `"]"`); err != nil {
				return nil, err
			}
			segs = append(segs, segment{name: name, pos: pos})
		default:
			return interpret(l, segs)
		}
	}
}

func (l *lexer) arguments() ([]any, error) {
	l.pos++ // (
	var args []any
	if l.accept(')') {
		return args, nil
	}
	for {
		v, err := l.value()
		if err != nil {
			return nil, err
		}
		args = append(args, v)
		if l.accept(')') {
			return args, nil
		}
		if !l.accept(',') {
			if l.eof() {
				return nil, l.fail("Unclosed (.")
			}
			return nil, l.fail(`Expected "," or ")".`)
		}
	}
}

func interpret(l *lexer, segs []segment) (*statement, error) {
	st := &statement{}
	i := 0
	// db.getSiblingDB("x") and db.getMongo().getDB("x") switch database.
	for i < len(segs) && segs[i].isCall {
		s := segs[i]
		if s.name == "getMongo" && len(s.args) == 0 && i+1 < len(segs) && segs[i+1].isCall && segs[i+1].name == "getDB" {
			i++
			s = segs[i]
		} else if s.name != "getSiblingDB" {
			break
		}
		name, ok := stringArg(s.args, 0)
		if !ok || len(s.args) != 1 {
			return nil, l.failAt(s.pos, "%s takes the name of a database.", s.name)
		}
		st.db = name
		i++
	}
	if i >= len(segs) {
		return nil, l.failAt(len(l.src), "%s", usage)
	}
	if s := segs[i]; s.isCall && s.name == "getCollection" {
		name, ok := stringArg(s.args, 0)
		if !ok || len(s.args) != 1 {
			return nil, l.failAt(s.pos, "getCollection takes the name of a collection.")
		}
		st.coll = name
		i++
	} else if s.isCall {
		st.kind = stDatabase
		st.method = call{name: s.name, args: s.args, pos: s.pos}
		i++
	} else {
		// db.system.users.find(): the properties before the first call
		// make up the collection's name.
		var parts []string
		for i < len(segs) && !segs[i].isCall {
			parts = append(parts, segs[i].name)
			i++
		}
		st.coll = strings.Join(parts, ".")
	}
	if st.kind != stDatabase {
		st.kind = stCollection
		if i >= len(segs) {
			return nil, l.failAt(len(l.src), "Call a method of the collection, such as db.%s.find().", st.coll)
		}
		s := segs[i]
		if !s.isCall {
			return nil, l.failAt(s.pos, "Call a method of the collection, such as db.%s.find().", st.coll)
		}
		st.method = call{name: s.name, args: s.args, pos: s.pos}
		i++
	}
	for ; i < len(segs); i++ {
		s := segs[i]
		if !s.isCall {
			return nil, l.failAt(s.pos, "%s is not a method.", s.name)
		}
		st.chain = append(st.chain, call{name: s.name, args: s.args, pos: s.pos})
	}
	return st, nil
}

func stringArg(args []any, i int) (string, bool) {
	if i < len(args) {
		s, ok := args[i].(string)
		return s, ok
	}
	return "", false
}

// isIdentifier reports whether name can follow "db." as it is.
func isIdentifier(name string) bool {
	if name == "" || !isIdentStart(name[0]) || name[0] >= 0x80 {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isIdentPart(name[i]) || name[i] >= 0x80 {
			return false
		}
	}
	return !dbMethods[name]
}

// collectionRef is how a command names a collection: db.orders, or
// db.getCollection("my-orders") when the name is not a plain identifier or
// is a method of db.
func collectionRef(name string) string {
	if isIdentifier(name) {
		return "db." + name
	}
	return "db.getCollection(" + quoted(name) + ")"
}

// dbMethods are names db.<name> reads as a method of the database, so a
// collection with that name needs getCollection.
var dbMethods = map[string]bool{
	"runCommand": true, "adminCommand": true, "aggregate": true, "getCollection": true,
	"getCollectionNames": true, "getCollectionInfos": true, "createCollection": true,
	"createView": true, "dropDatabase": true, "stats": true, "serverStatus": true,
	"version": true, "getName": true, "getSiblingDB": true, "getMongo": true, "hostInfo": true,
	"currentOp": true, "killOp": true, "getUsers": true, "getRoles": true, "createUser": true,
	"dropUser": true, "hello": true, "isMaster": true, "serverBuildInfo": true, "ping": true,
}

// readMethods of a collection never change data.
var readMethods = map[string]bool{
	"find": true, "findOne": true, "countDocuments": true, "count": true, "estimatedDocumentCount": true,
	"distinct": true, "getIndexes": true, "getIndexSpecs": true, "indexes": true, "stats": true,
	"getName": true, "getFullName": true,
}

// readDatabaseMethods of db never change data.
var readDatabaseMethods = map[string]bool{
	"getCollectionNames": true, "getCollectionInfos": true, "stats": true, "serverStatus": true,
	"version": true, "getName": true, "hostInfo": true, "currentOp": true, "getUsers": true,
	"getRoles": true, "getUser": true, "getRole": true, "hello": true, "isMaster": true,
	"serverBuildInfo": true, "ping": true,
}

// readCommands are server commands that only read.
var readCommands = map[string]bool{
	"find": true, "count": true, "distinct": true, "listCollections": true, "listIndexes": true,
	"listDatabases": true, "dbStats": true, "collStats": true, "serverStatus": true, "buildInfo": true,
	"buildinfo": true, "hello": true, "isMaster": true, "ismaster": true, "ping": true,
	"connectionStatus": true, "hostInfo": true, "usersInfo": true, "rolesInfo": true, "explain": true,
	"getParameter": true, "getCmdLineOpts": true, "replSetGetStatus": true, "listCommands": true,
	"dataSize": true, "top": true, "whatsmyuri": true, "features": true, "getLog": true,
}

// Classify reads one command (for AI agents): read reports whether it only
// reads. use is refused, since an agent's session is shared between calls.
func Classify(text string) (read bool, err error) {
	st, err := parseStatement(text)
	if err != nil {
		return false, errors.New(err.Error())
	}
	if st == nil {
		return false, errors.New("Enter a mongosh command, such as db.orders.find({}).")
	}
	switch st.kind {
	case stShow:
		return true, nil
	case stUse:
		return false, errors.New(`use is not available here: name the database with db.getSiblingDB("name").collection.find(...).`)
	case stDatabase:
		switch st.method.name {
		case "runCommand", "adminCommand":
			cmd, err := commandDoc(st.method)
			if err != nil || len(cmd) == 0 {
				return false, nil
			}
			if cmd[0].Key == "aggregate" {
				p, _ := lookup(cmd, "pipeline")
				arr, _ := p.(bson.A)
				return !writesOut(arr), nil
			}
			return readCommands[cmd[0].Key], nil
		case "aggregate":
			arr, _ := st.method.arg(0).(bson.A)
			return !writesOut(arr), nil
		}
		return readDatabaseMethods[st.method.name], nil
	}
	for _, c := range st.chain {
		if c.name == "explain" {
			// explain plans a write without applying it.
			return true, nil
		}
	}
	if st.method.name == "explain" {
		return true, nil
	}
	if st.method.name == "aggregate" {
		q, err := buildQuery(st, 0)
		if err != nil {
			return false, errors.New(err.Error())
		}
		return !writesOut(q.pipeline), nil
	}
	return readMethods[st.method.name], nil
}
