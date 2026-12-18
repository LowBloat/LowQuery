// Package mongodb is the MongoDB session, over the official Go driver
// (MongoDB 4.0 and later, replica sets, sharded clusters and Atlas).
//
//   - The editor takes mongosh commands: db.orders.find({...}).sort({...}),
//     db.orders.aggregate([...]), insertOne, updateMany, show collections,
//     use shop, db.runCommand({...})... (shell.go). Their arguments are
//     JavaScript literals with the shell's constructors (literal.go). There
//     is no JavaScript engine: variables, functions and loops are refused.
//   - Every method becomes the server command it stands for (find,
//     aggregate, insert, update, findAndModify...), sent with RunCommand, so
//     options go to the server as written and their types stay exact.
//   - Row limits are applied by the server: find gets limit = maxRows + 1
//     (or the user's smaller limit) and aggregate a final $limit stage.
//   - Documents become rows: one column per top-level field, in the order
//     the fields first appear, _id first. Nested documents and arrays are
//     shell literals (format.go). A command's reply is shown as field/value
//     rows.
//   - The rows of a find on a collection can be edited when they include
//     _id (edit.go). With a replica set the save runs in a transaction;
//     on a standalone server the writes run one by one.
//   - There are no transactions in the editor: the session is always in
//     autocommit mode.
//   - Cancel cancels the call's context: the driver closes the connection,
//     and the server stops the operation once it sees the client is gone.
//   - The schema browser shows databases as schemas and collections and
//     views as objects; a collection's columns are the fields of a sample of
//     its documents.
package mongodb

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/model"
)

const (
	defaultPort     = 27017
	defaultDatabase = "test"
	connectTimeout  = 15 * time.Second
	// preferTLSTimeout bounds the TLS handshake that checks whether the
	// server speaks TLS.
	preferTLSTimeout   = 5 * time.Second
	binaryPreviewBytes = 32 * 1024
	// sampleSize is the number of documents read to list a collection's
	// fields.
	sampleSize = 100
	// MaxCollections is the number of collections listed per database.
	MaxCollections = 5000

	noTransactions = "MongoDB commands in the editor run on their own; there is no transaction to open or end."
)

// systemDatabases are listed after the user's.
var systemDatabases = map[string]bool{"admin": true, "config": true, "local": true}

// Session is one MongoDB client (the driver keeps a pool per server).
type Session struct {
	// lock serializes calls; Cancel takes stopMu only.
	lock   chan struct{}
	client *mongo.Client

	stopMu sync.Mutex
	stop   context.CancelFunc

	dbMu sync.Mutex
	db   string

	serverVersion string
	currentUser   *string
	// collections caches whether a name is a view, for edits.
	views map[[2]string]bool
}

var _ drivers.Session = (*Session)(nil)

// Connect opens a session. password nil means none.
func Connect(ctx context.Context, p model.ConnectionProfile, password *string) (*Session, error) {
	build, database, err := clientOptions(p, password)
	if err != nil {
		return nil, err
	}
	var client *mongo.Client
	uri := strings.TrimSpace(p.ConnectString) != ""
	mode := p.SslMode
	if uri {
		// The connection string says whether to use TLS (tls=true, or
		// mongodb+srv://).
		mode = model.SslDisable
	}
	switch mode {
	case model.SslRequire, model.SslVerifyFull, model.SslPrefer:
		hosts, _ := hostList(p.Host, p.Port)
		cfg := lenientTLS()
		if mode == model.SslVerifyFull {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		// The driver retries a failed handshake until its timeout, so a
		// direct handshake tells quickly whether the server speaks TLS.
		if probeErr := probeTLS(ctx, hosts[0], cfg); probeErr != nil {
			if mode != model.SslPrefer {
				if ctx.Err() != nil {
					return nil, apperr.CancelledErr()
				}
				return nil, apperr.Newf(apperr.Connection, "TLS connection failed: %v", probeErr)
			}
			client, err = open(ctx, build(), connectTimeout)
			break
		}
		client, err = open(ctx, build().SetTLSConfig(cfg), connectTimeout)
	default:
		client, err = open(ctx, build(), connectTimeout)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, apperr.CancelledErr()
		}
		return nil, connectError(err)
	}
	s := &Session{lock: make(chan struct{}, 1), client: client, db: database, views: map[[2]string]bool{}}
	s.describe(ctx)
	return s, nil
}

// probeTLS runs a TLS handshake with host. A server without TLS closes
// the connection or answers with something else.
func probeTLS(ctx context.Context, host string, cfg *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, preferTLSTimeout)
	defer cancel()
	c := cfg.Clone()
	if h, _, err := net.SplitHostPort(host); err == nil && c.ServerName == "" {
		c.ServerName = h
	}
	d := tls.Dialer{Config: c}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return err
	}
	return conn.Close()
}

func lenientTLS() *tls.Config {
	return &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
}

// clientOptions reads the profile: a connection string (mongodb:// or
// mongodb+srv://), or hosts, port and TLS mode. The user and password of
// the profile replace those of the string; the password never needs to be
// in it. Returns a builder (each attempt needs fresh options) and the
// database to start in.
func clientOptions(p model.ConnectionProfile, password *string) (func() *options.ClientOptions, string, error) {
	database := strings.TrimSpace(p.Database)
	user := strings.TrimSpace(p.User)
	authSource := strings.TrimSpace(p.AuthSource)
	uri := strings.TrimSpace(p.ConnectString)
	base := func() *options.ClientOptions {
		return options.Client().
			SetAppName("LowQuery").
			SetConnectTimeout(connectTimeout).
			SetServerSelectionTimeout(connectTimeout)
	}
	if uri != "" {
		lower := strings.ToLower(uri)
		if !strings.HasPrefix(lower, "mongodb://") && !strings.HasPrefix(lower, "mongodb+srv://") {
			return nil, "", apperr.New(apperr.Invalid, "The connection string must start with mongodb:// or mongodb+srv://.")
		}
		if err := base().ApplyURI(uri).Validate(); err != nil {
			return nil, "", apperr.Newf(apperr.Invalid, "Invalid connection string: %v", err)
		}
		if database == "" {
			database = uriDatabase(uri)
		}
		build := func() *options.ClientOptions {
			o := base().ApplyURI(uri)
			if user != "" || password != nil || authSource != "" {
				cred := options.Credential{}
				if o.Auth != nil {
					cred = *o.Auth
				}
				if user != "" {
					cred.Username = user
				}
				if password != nil {
					cred.Password = *password
					cred.PasswordSet = true
				}
				if authSource != "" {
					cred.AuthSource = authSource
				}
				if cred.Username != "" || cred.AuthMechanism != "" {
					o.SetAuth(cred)
				}
			}
			return o
		}
		return build, orDefault(database), nil
	}

	hosts, err := hostList(p.Host, p.Port)
	if err != nil {
		return nil, "", err
	}
	build := func() *options.ClientOptions {
		// One host connects to that server as mongosh does
		// (directConnection), so a replica set member is reachable even when
		// the names the set advertises are not.
		o := base().SetHosts(hosts).SetDirect(len(hosts) == 1)
		if user != "" {
			src := authSource
			if src == "" {
				src = "admin"
			}
			cred := options.Credential{Username: user, AuthSource: src}
			if password != nil {
				cred.Password = *password
				cred.PasswordSet = true
			}
			o.SetAuth(cred)
		}
		return o
	}
	return build, orDefault(database), nil
}

func orDefault(database string) string {
	if database == "" {
		return defaultDatabase
	}
	return database
}

// hostList reads "host", "host:port" or several of them separated by
// commas; a host without a port gets the profile's.
func hostList(text string, port uint16) ([]string, error) {
	if port == 0 {
		port = defaultPort
	}
	var hosts []string
	for _, h := range strings.Split(text, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(h); err == nil {
			hosts = append(hosts, h)
			continue
		}
		hosts = append(hosts, net.JoinHostPort(strings.Trim(h, "[]"), strconv.Itoa(int(port))))
	}
	if len(hosts) == 0 {
		return nil, apperr.New(apperr.Invalid, "Enter the server's host.")
	}
	return hosts, nil
}

// uriDatabase is the database in the path of a connection string, "" when
// none.
func uriDatabase(uri string) string {
	rest := uri[strings.Index(uri, "://")+3:]
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	rest, _, _ = strings.Cut(rest, "?")
	_, db, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	return strings.TrimSpace(db)
}

// open connects and checks the server answers (the driver connects
// lazily).
func open(ctx context.Context, o *options.ClientOptions, timeout time.Duration) (*mongo.Client, error) {
	o.SetServerSelectionTimeout(timeout).SetConnectTimeout(timeout)
	client, err := mongo.Connect(o)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := client.Database("admin").RunCommand(pctx, bson.D{{Key: "ping", Value: 1}}).Err(); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	return client, nil
}

// describe reads the server version and the signed-in user.
func (s *Session) describe(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	admin := s.client.Database("admin")
	if raw, err := admin.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Raw(); err == nil {
		version, _ := raw.Lookup("version").StringValueOK()
		s.serverVersion = strings.TrimSpace("MongoDB " + version)
		if fv, ok := raw.Lookup("ferretdb", "version").StringValueOK(); ok {
			s.serverVersion = "FerretDB " + strings.TrimPrefix(fv, "v")
		}
	} else {
		s.serverVersion = "MongoDB"
	}
	if raw, err := admin.RunCommand(ctx, bson.D{{Key: "connectionStatus", Value: 1}}).Raw(); err == nil {
		if users, ok := raw.Lookup("authInfo", "authenticatedUsers").ArrayOK(); ok {
			if values, err := users.Values(); err == nil && len(values) > 0 {
				if doc, ok := values[0].DocumentOK(); ok {
					if u, ok := doc.Lookup("user").StringValueOK(); ok {
						s.currentUser = &u
					}
				}
			}
		}
	}
}

func (s *Session) Engine() model.Engine  { return model.MongoDB }
func (s *Session) ServerVersion() string { return s.serverVersion }
func (s *Session) CurrentUser() *string  { return s.currentUser }

func (s *Session) CurrentSchema() *string {
	return model.Str(s.database())
}

func (s *Session) database() string {
	s.dbMu.Lock()
	defer s.dbMu.Unlock()
	return s.db
}

func (s *Session) TxState() model.TxState {
	return model.TxState{Autocommit: true}
}

// acquire takes the session lock and returns the context of the call,
// which Cancel or ctx stop. release clears both.
func (s *Session) acquire(ctx context.Context) (context.Context, func(), error) {
	if ctx.Err() != nil {
		return nil, nil, apperr.CancelledErr()
	}
	select {
	case s.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, apperr.CancelledErr()
	}
	if s.client == nil {
		<-s.lock
		return nil, nil, apperr.Connectionf("The connection is closed.")
	}
	opCtx, cancel := context.WithCancel(ctx)
	s.stopMu.Lock()
	s.stop = cancel
	s.stopMu.Unlock()
	return opCtx, func() {
		s.stopMu.Lock()
		s.stop = nil
		s.stopMu.Unlock()
		cancel()
		<-s.lock
	}, nil
}

// Cancel stops the running call, if any.
func (s *Session) Cancel(context.Context) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stop != nil {
		s.stop()
	}
	return nil
}

// Close stops the running call, if any, and disconnects.
func (s *Session) Close() error {
	_ = s.Cancel(context.Background())
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	if s.client != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.client.Disconnect(ctx)
		s.client = nil
	}
	return nil
}

func (s *Session) SetAutocommit(_ context.Context, on bool) (model.TxState, error) {
	if on {
		return s.TxState(), nil
	}
	return s.TxState(), apperr.New(apperr.Invalid, noTransactions)
}

func (s *Session) EndTransaction(context.Context, bool) (model.TxState, error) {
	return s.TxState(), apperr.New(apperr.Invalid, noTransactions)
}

// fail maps an error of a call made with ctx; a stopped call is cancelled.
func fail(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return apperr.CancelledErr()
	}
	return mapError(err)
}

func (s *Session) Execute(ctx context.Context, req model.ExecRequest) (*model.ExecResult, error) {
	st, err := parseStatement(req.SQL)
	if err != nil {
		return nil, syntaxErr(req.SQL, err)
	}
	if st == nil {
		r := &model.ExecResult{}
		r.Normalize()
		return r, nil
	}
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	started := time.Now()
	f := formatter{binLimit: drivers.BinaryLimit(ctx, binaryPreviewBytes)}
	r, err := s.run(opCtx, st, req.MaxRows, f)
	if err != nil {
		var se *syntaxError
		if errors.As(err, &se) {
			return nil, syntaxErr(req.SQL, err)
		}
		return nil, fail(opCtx, err)
	}
	r.ElapsedMs = uint64(time.Since(started).Milliseconds())
	r.Normalize()
	return r, nil
}

// syntaxErr reports a mistake in the command, with its position in
// characters for the editor.
func syntaxErr(text string, err error) error {
	var se *syntaxError
	if !errors.As(err, &se) {
		return err
	}
	pos := utf8.RuneCountInString(text[:min(se.pos, len(text))])
	return &apperr.Error{Kind: apperr.Database, Code: "SyntaxError", Message: se.msg, Position: &pos}
}

// ListSchemas returns the databases the user can see, the current one
// included, with admin, config and local last.
func (s *Session) ListSchemas(ctx context.Context) ([]string, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	names, err := s.databaseNames(opCtx)
	if err != nil {
		return nil, fail(opCtx, err)
	}
	return names, nil
}

func (s *Session) databaseNames(ctx context.Context) ([]string, error) {
	current := s.database()
	raw, err := s.client.Database("admin").RunCommand(ctx, bson.D{
		{Key: "listDatabases", Value: 1},
		{Key: "nameOnly", Value: true},
		{Key: "authorizedDatabases", Value: true},
	}).Raw()
	var names []string
	if err != nil {
		// A user without listDatabases still sees its own database.
		if ctx.Err() != nil || !isServerError(err) {
			return nil, err
		}
	} else if dbs, ok := raw.Lookup("databases").ArrayOK(); ok {
		values, _ := dbs.Values()
		for _, v := range values {
			if doc, ok := v.DocumentOK(); ok {
				if name, ok := doc.Lookup("name").StringValueOK(); ok {
					names = append(names, name)
				}
			}
		}
	}
	if !slices.Contains(names, current) {
		names = append(names, current)
	}
	slices.SortFunc(names, func(a, b string) int {
		if sa, sb := systemDatabases[a], systemDatabases[b]; sa != sb {
			if sa {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
	return names, nil
}

// ListObjects returns the collections and views of a database, by kind
// then name, without the system collections.
func (s *Session) ListObjects(ctx context.Context, schema string) ([]model.DbObject, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	infos, err := s.collectionInfos(opCtx, schema, bson.D{})
	if err != nil {
		return nil, fail(opCtx, err)
	}
	objects := []model.DbObject{}
	for _, info := range infos {
		// system.views, system.profile, system.js...: internal, still
		// reachable from the editor.
		if strings.HasPrefix(info.name, "system.") {
			continue
		}
		objects = append(objects, model.DbObject{Name: info.name, Kind: info.kind})
		s.views[[2]string{schema, info.name}] = info.kind == "view"
	}
	slices.SortFunc(objects, func(a, b model.DbObject) int {
		if a.Kind != b.Kind {
			// Collections before views.
			if a.Kind == "collection" {
				return -1
			}
			if b.Kind == "collection" {
				return 1
			}
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(objects) > MaxCollections {
		objects = objects[:MaxCollections]
	}
	return objects, nil
}

type collectionInfo struct {
	name string
	// collection or view (time series collections are collections).
	kind    string
	options bson.Raw
}

func (s *Session) collectionInfos(ctx context.Context, database string, filter bson.D) ([]collectionInfo, error) {
	cur, err := s.client.Database(database).RunCommandCursor(ctx, bson.D{
		{Key: "listCollections", Value: 1},
		{Key: "filter", Value: filter},
		{Key: "authorizedCollections", Value: true},
	})
	if err != nil {
		return nil, err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	var out []collectionInfo
	for cur.Next(ctx) {
		name, _ := cur.Current.Lookup("name").StringValueOK()
		typ, _ := cur.Current.Lookup("type").StringValueOK()
		kind := "collection"
		if typ == "view" {
			kind = "view"
		}
		opts, _ := cur.Current.Lookup("options").DocumentOK()
		out = append(out, collectionInfo{name: name, kind: kind, options: slices.Clone(opts)})
	}
	return out, cur.Err()
}

// ListColumns returns the top-level fields of a sample of the collection's
// documents, _id first, with the types seen. A field missing from some
// documents is nullable.
func (s *Session) ListColumns(ctx context.Context, schema, table string) ([]model.DbColumn, error) {
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	cur, err := s.client.Database(schema).RunCommandCursor(opCtx, bson.D{
		{Key: "find", Value: table},
		{Key: "filter", Value: bson.D{}},
		{Key: "limit", Value: sampleSize},
		{Key: "batchSize", Value: sampleSize},
	})
	if err != nil {
		return nil, fail(opCtx, err)
	}
	defer cur.Close(context.WithoutCancel(opCtx))
	t := newTable()
	for cur.Next(opCtx) {
		if err := t.add(cur.Current); err != nil {
			return nil, err
		}
	}
	if err := cur.Err(); err != nil {
		return nil, fail(opCtx, err)
	}
	columns := []model.DbColumn{}
	for i, name := range t.names {
		missing := false
		for _, row := range t.rows {
			if v := row[i]; v.Type == 0 || v.Type == bson.TypeNull || v.Type == bson.TypeUndefined {
				missing = true
				break
			}
		}
		columns = append(columns, model.DbColumn{
			Name:       name,
			TypeName:   t.typeName(i),
			Nullable:   missing,
			PrimaryKey: name == "_id",
		})
	}
	return columns, nil
}

// Stream runs a find or aggregate and sends every document as a row. The
// columns are all the top-level fields of the result: those of the first
// documents in their order, then any others in name order.
func (s *Session) Stream(ctx context.Context, sql string, sink chan<- drivers.StreamEvent) (uint64, error) {
	st, err := parseStatement(sql)
	if err != nil {
		return 0, syntaxErr(sql, err)
	}
	if st == nil || st.kind != stCollection || (st.method.name != "find" && st.method.name != "aggregate") {
		return 0, apperr.New(apperr.Invalid, "Only find and aggregate results can be exported.")
	}
	opCtx, release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	db := s.target(st)
	q, err := buildQuery(st, 0)
	if err != nil {
		return 0, err
	}
	if q.explain != "" || q.count {
		return 0, apperr.New(apperr.Invalid, "Only find and aggregate results can be exported.")
	}
	fields, err := s.fieldNames(opCtx, db, st.coll, q)
	if err != nil {
		return 0, fail(opCtx, err)
	}
	cur, err := s.client.Database(db).RunCommandCursor(opCtx, q.command)
	if err != nil {
		return 0, fail(opCtx, err)
	}
	defer cur.Close(context.WithoutCancel(opCtx))
	f := formatter{binLimit: drivers.BinaryLimit(ctx, binaryPreviewBytes)}
	t := newTable()
	var rows uint64
	sent := false
	flush := func() bool {
		if !sent {
			for _, name := range fields {
				t.column(name)
			}
			select {
			case sink <- drivers.StreamEvent{Columns: t.columns()}:
			case <-opCtx.Done():
				return false
			}
			sent = true
			t.fixed = true
		}
		if len(t.rows) == 0 {
			return true
		}
		batch := t.cells(f)
		t.rows = t.rows[:0]
		select {
		case sink <- drivers.StreamEvent{Rows: batch}:
			rows += uint64(len(batch))
			return true
		case <-opCtx.Done():
			return false
		}
	}
	for cur.Next(opCtx) {
		if err := t.add(cur.Current); err != nil {
			return rows, err
		}
		if len(t.rows) >= drivers.StreamBatch {
			if !flush() {
				return rows, apperr.CancelledErr()
			}
		}
	}
	if err := cur.Err(); err != nil {
		return rows, fail(opCtx, err)
	}
	if !flush() {
		return rows, apperr.CancelledErr()
	}
	return rows, nil
}

// fieldNames lists the top-level fields of a query's documents, from the
// server: those of the first documents in order, then the rest sorted.
func (s *Session) fieldNames(ctx context.Context, db, coll string, q *query) ([]string, error) {
	var first []string
	seen := map[string]bool{}
	firstCmd := q.withLimit(1000)
	cur, err := s.client.Database(db).RunCommandCursor(ctx, firstCmd)
	if err != nil {
		return nil, err
	}
	for cur.Next(ctx) {
		elems, _ := cur.Current.Elements()
		for _, e := range elems {
			if !seen[e.Key()] {
				seen[e.Key()] = true
				first = append(first, e.Key())
			}
		}
	}
	err = cur.Err()
	_ = cur.Close(context.WithoutCancel(ctx))
	if err != nil {
		return nil, err
	}
	all, err := s.client.Database(db).RunCommandCursor(ctx, q.keysCommand(coll))
	if err != nil {
		// Older servers or unusual projections: the first documents' fields.
		if isServerError(err) {
			return withID(first), nil
		}
		return nil, err
	}
	defer all.Close(context.WithoutCancel(ctx))
	var rest []string
	for all.Next(ctx) {
		if k, ok := all.Current.Lookup("_id").StringValueOK(); ok && !seen[k] {
			seen[k] = true
			rest = append(rest, k)
		}
	}
	if err := all.Err(); err != nil {
		if isServerError(err) {
			return withID(first), nil
		}
		return nil, err
	}
	slices.Sort(rest)
	return withID(append(first, rest...)), nil
}

// withID puts _id first.
func withID(names []string) []string {
	if i := slices.Index(names, "_id"); i > 0 {
		names = append([]string{"_id"}, slices.Delete(names, i, i+1)...)
	}
	return names
}

// target is the database a statement runs in.
func (s *Session) target(st *statement) string {
	if st.db != "" {
		return st.db
	}
	return s.database()
}

// Errors

// mapError turns driver errors into the app's: server errors keep their
// code name (or number) as the code, network failures are connection
// errors.
func mapError(err error) error {
	var ae *apperr.Error
	if errors.As(err, &ae) {
		return ae
	}
	if errors.Is(err, context.Canceled) {
		return apperr.CancelledErr()
	}
	if mongo.IsNetworkError(err) || errors.Is(err, mongo.ErrClientDisconnected) {
		return apperr.New(apperr.Connection, err.Error())
	}
	if mongo.IsTimeout(err) {
		return apperr.New(apperr.Connection, "Timed out waiting for the server. "+err.Error())
	}
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		return serverErr(ce.Code, ce.Name, ce.Message)
	}
	var we mongo.WriteException
	if errors.As(err, &we) {
		if len(we.WriteErrors) > 0 {
			e := we.WriteErrors[0]
			return serverErr(int32(e.Code), "", e.Message)
		}
		if we.WriteConcernError != nil {
			return serverErr(int32(we.WriteConcernError.Code), we.WriteConcernError.Name, we.WriteConcernError.Message)
		}
	}
	var se mongo.ServerError
	if errors.As(err, &se) {
		return &apperr.Error{Kind: apperr.Database, Message: err.Error()}
	}
	return apperr.New(apperr.Database, err.Error())
}

func serverErr(code int32, name, message string) *apperr.Error {
	label := name
	if label == "" {
		label = strconv.Itoa(int(code))
	} else if code != 0 {
		label = name + " (" + strconv.Itoa(int(code)) + ")"
	}
	e := &apperr.Error{Kind: apperr.Database, Message: message, Code: label}
	if code == 13 || code == 18 {
		// Unauthorized, AuthenticationFailed.
		e.Hint = "Check the user's roles on this database."
	}
	return e
}

func isServerError(err error) bool {
	var se mongo.ServerError
	return errors.As(err, &se)
}

func isAuthError(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		return ce.Code == 18
	}
	return strings.Contains(err.Error(), "auth error") || strings.Contains(err.Error(), "Authentication failed")
}

func connectError(err error) error {
	msg := err.Error()
	switch {
	case isAuthError(err):
		return &apperr.Error{Kind: apperr.Connection, Code: "AuthenticationFailed (18)", Message: "Invalid username or password.",
			Hint: "The user is checked against the authentication database (admin unless set)."}
	case strings.Contains(msg, "server selection timeout"), strings.Contains(msg, "context deadline exceeded"):
		return apperr.New(apperr.Connection, "Timed out connecting to the server. "+msg)
	}
	e := apperr.From(mapError(err))
	out := *e
	out.Kind = apperr.Connection
	return &out
}
