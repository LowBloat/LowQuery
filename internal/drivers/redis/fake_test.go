package redis

// Session tests against a minimal in-process RESP server, so connection,
// command flow, state tracking and cancel run without a real Redis.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/model"
)

type fakeServer struct {
	ln net.Listener
	// handle returns the raw reply to a command; "" falls back to
	// defaultReply.
	handle func(args []string) string

	mu       sync.Mutex
	commands [][]byte // every command, its arguments joined by spaces
	rawArgs  [][][]byte

	blocked   atomic.Int32
	unblocked chan struct{}
}

func newFake(t *testing.T, handle func(args []string) string) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{ln: ln, handle: handle, unblocked: make(chan struct{}, 1)}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeServer) port() uint16 { return uint16(f.ln.Addr().(*net.TCPAddr).Port) }

func (f *fakeServer) profile() model.ConnectionProfile {
	p := model.DefaultProfile()
	p.Engine = model.Redis
	p.Host = "127.0.0.1"
	p.Port = f.port()
	p.SslMode = model.SslDisable
	return p
}

func (f *fakeServer) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		args, err := readCommand(r)
		if err != nil {
			// Not RESP (a TLS hello, for example): hang up.
			return
		}
		texts := make([]string, len(args))
		for i, a := range args {
			texts[i] = string(a)
		}
		f.mu.Lock()
		f.commands = append(f.commands, []byte(strings.Join(texts, " ")))
		f.rawArgs = append(f.rawArgs, args)
		f.mu.Unlock()
		reply := ""
		if f.handle != nil {
			reply = f.handle(texts)
		}
		if reply == "" {
			reply = f.defaultReply(texts)
		}
		if _, err := io.WriteString(c, reply); err != nil {
			return
		}
	}
}

func readCommand(r *bufio.Reader) ([][]byte, error) {
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "*") {
		return nil, errors.New("not a command")
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	args := make([][]byte, n)
	for i := range args {
		head, err := r.ReadString('\n')
		if err != nil || !strings.HasPrefix(head, "$") {
			return nil, errors.New("not a bulk string")
		}
		size, err := strconv.Atoi(strings.TrimSpace(head[1:]))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = buf[:size]
	}
	return args, nil
}

func bulkReply(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }

func (f *fakeServer) defaultReply(args []string) string {
	name := strings.ToUpper(args[0])
	sub := ""
	if len(args) > 1 {
		sub = strings.ToUpper(args[1])
	}
	switch {
	case name == "HELLO":
		return "%1\r\n$6\r\nserver\r\n$5\r\nredis\r\n"
	case name == "CLIENT" && sub == "ID":
		return ":7\r\n"
	case name == "CLIENT" && sub == "UNBLOCK":
		if f.blocked.Load() > 0 {
			f.unblocked <- struct{}{}
			return ":1\r\n"
		}
		return ":0\r\n"
	case name == "BLPOP":
		f.blocked.Add(1)
		defer f.blocked.Add(-1)
		select {
		case <-f.unblocked:
			return "-UNBLOCKED client unblocked via CLIENT UNBLOCK\r\n"
		case <-time.After(10 * time.Second):
			return "*-1\r\n"
		}
	case name == "INFO":
		return bulkReply("# Server\r\nredis_version:7.4.1\r\n")
	case name == "ACL" && sub == "WHOAMI":
		return bulkReply("default")
	case name == "PING":
		return "+PONG\r\n"
	case name == "CLIENT", name == "SELECT", name == "SET":
		return "+OK\r\n"
	}
	return "-ERR unknown command '" + args[0] + "'\r\n"
}

func (f *fakeServer) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.commands))
	for i, c := range f.commands {
		out[i] = string(c)
	}
	return out
}

func (f *fakeServer) hasCommand(cmd string) bool {
	for _, c := range f.received() {
		if c == cmd {
			return true
		}
	}
	return false
}

func connectFake(t *testing.T, f *fakeServer, p model.ConnectionProfile, password *string) *Session {
	t.Helper()
	s, err := Connect(context.Background(), p, password)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func run(t *testing.T, s *Session, line string) *model.ExecResult {
	t.Helper()
	r, err := s.Execute(context.Background(), model.ExecRequest{SQL: line, MaxRows: 100})
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return r
}

func runErr(t *testing.T, s *Session, line string) *apperr.Error {
	t.Helper()
	_, err := s.Execute(context.Background(), model.ExecRequest{SQL: line, MaxRows: 100})
	if err == nil {
		t.Fatalf("%s: no error", line)
	}
	return apperr.From(err)
}

func first(r *model.ExecResult) string {
	if len(r.Rows) == 0 || len(r.Rows[0]) == 0 || r.Rows[0][0] == nil {
		return "<nil>"
	}
	return *r.Rows[0][0]
}

func TestFakeSession(t *testing.T) {
	f := newFake(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HGETALL":
			return "%2\r\n$2\r\nf1\r\n$2\r\nv1\r\n$2\r\nf2\r\n:7\r\n"
		case "GET":
			return "-WRONGTYPE Operation against a key holding the wrong kind of value\r\n"
		case "MULTI":
			return "+OK\r\n"
		case "SET":
			if len(args) > 1 && args[1] == "tx" {
				return "+QUEUED\r\n"
			}
		case "EXEC":
			return "*1\r\n+OK\r\n"
		}
		return ""
	})
	p := f.profile()
	p.Database = "3"
	s := connectFake(t, f, p, nil)
	eq(t, s.Engine(), model.Redis)
	eq(t, s.ServerVersion(), "Redis 7.4.1")
	eq(t, *s.CurrentSchema(), "db3")
	eq(t, *s.CurrentUser(), "default")
	eq(t, f.hasCommand("SELECT 3"), true)
	eq(t, f.hasCommand("CLIENT SETNAME LowQuery"), true)
	eq(t, s.TxState(), model.TxState{Autocommit: true})

	// Arguments are sent as raw bytes.
	r := run(t, s, `SET k "\xff"`)
	eq(t, first(r), "OK")
	f.mu.Lock()
	last := f.rawArgs[len(f.rawArgs)-1]
	f.mu.Unlock()
	eq(t, last, [][]byte{[]byte("SET"), []byte("k"), {0xff}})

	r = run(t, s, "hgetall h")
	eq(t, len(r.Columns), 2)
	eq(t, r.Columns[0].Name, "field")
	eq(t, *r.Rows[1][1], "7")
	eq(t, r.Notices, []string{})

	for _, line := range []string{"# comment", "// comment", "   "} {
		r = run(t, s, line)
		if r.Columns != nil || len(r.Rows) != 0 {
			t.Fatalf("%q: %+v", line, r)
		}
	}
	e := runErr(t, s, "subscribe news")
	eq(t, e.Kind, apperr.Invalid)
	eq(t, e.Message, "SUBSCRIBE is not supported in the query editor.")
	eq(t, runErr(t, s, "CLIENT REPLY OFF").Message, "CLIENT REPLY is not supported in the query editor.")
	eq(t, runErr(t, s, `GET "abc`).Kind, apperr.Invalid)

	e = runErr(t, s, "GET k")
	eq(t, e.Kind, apperr.Database)
	eq(t, e.Code, "WRONGTYPE")

	if _, err := s.SetAutocommit(context.Background(), false); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("set autocommit off: %v", err)
	}
	if st, err := s.SetAutocommit(context.Background(), true); err != nil || !st.Autocommit {
		t.Fatalf("set autocommit on: %v %v", st, err)
	}

	eq(t, run(t, s, "MULTI").InTransaction, true)
	r = run(t, s, "SET tx 1")
	eq(t, first(r), "QUEUED")
	eq(t, r.InTransaction, true)
	if _, err := s.ListSchemas(context.Background()); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("list schemas in MULTI: %v", err)
	}
	st, err := s.EndTransaction(context.Background(), true)
	if err != nil || st.InTransaction {
		t.Fatalf("exec: %v %v", st, err)
	}
	// Nothing to end.
	if st, err := s.EndTransaction(context.Background(), false); err != nil || st.InTransaction {
		t.Fatalf("discard: %v %v", st, err)
	}

	cols, err := s.ListColumns(context.Background(), "db0", "k")
	if err != nil || cols == nil || len(cols) != 0 {
		t.Fatalf("list columns: %v %v", cols, err)
	}
	if _, err := s.ObjectDDL(context.Background(), "db0", "k", "string"); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("object ddl: %v", err)
	}
	if _, err := s.ApplyChanges(context.Background(), model.ApplyRequest{}); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("apply changes: %v", err)
	}
	if _, err := s.Stream(context.Background(), "GET k", nil); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("stream: %v", err)
	}
}

func TestFakeListsDatabasesAndKeys(t *testing.T) {
	f := newFake(t, func(args []string) string {
		cmd := strings.ToUpper(strings.Join(args, " "))
		switch {
		case cmd == "INFO KEYSPACE":
			return bulkReply("# Keyspace\r\ndb0:keys=1\r\ndb5:keys=2\r\n")
		case cmd == "CONFIG GET DATABASES":
			return "%1\r\n$9\r\ndatabases\r\n$2\r\n16\r\n"
		case cmd == "SCAN 0 COUNT 500":
			return "*2\r\n$1\r\n9\r\n*2\r\n$1\r\nb\r\n$1\r\na\r\n"
		case cmd == "SCAN 9 COUNT 500":
			return "*2\r\n$1\r\n0\r\n*3\r\n$1\r\nc\r\n$1\r\na\r\n$1\r\n\xff\r\n"
		case args[0] == "TYPE":
			switch args[1] {
			case "a":
				return "+string\r\n"
			case "b":
				return "+hash\r\n"
			case "\xff":
				return "+ReJSON-RL\r\n"
			}
			return "+none\r\n"
		}
		return ""
	})
	s := connectFake(t, f, f.profile(), nil)
	schemas, err := s.ListSchemas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, len(schemas), 16)
	eq(t, schemas[:4], []string{"db0", "db5", "db1", "db2"})

	objects, err := s.ListObjects(context.Background(), "db5")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, objects, []model.DbObject{
		{Name: "b", Kind: "hash"},
		{Name: `"\xff"`, Kind: "json"},
		{Name: "a", Kind: "string"},
	})
	got := f.received()
	eq(t, f.hasCommand("SELECT 5"), true)
	// The session is back on its own database.
	eq(t, got[len(got)-1], "SELECT 0")

	if _, err := s.ListObjects(context.Background(), "nope"); apperr.From(err).Kind != apperr.Invalid {
		t.Fatalf("unknown database: %v", err)
	}
}

func TestFakeAuthErrors(t *testing.T) {
	// RESP3 server: HELLO and AUTH answer WRONGPASS.
	f := newFake(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO", "AUTH":
			return "-WRONGPASS invalid username-password pair or user is disabled.\r\n"
		}
		return ""
	})
	p := f.profile()
	p.User = "lq_test"
	_, err := Connect(context.Background(), p, model.Str("wrong"))
	e := apperr.From(err)
	eq(t, e.Kind, apperr.Connection)
	eq(t, e.Code, "WRONGPASS")

	// RESP2 server (no HELLO): AUTH answers ERR.
	f = newFake(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "-ERR unknown command 'HELLO'\r\n"
		case "AUTH":
			return "-ERR invalid password\r\n"
		}
		return ""
	})
	_, err = Connect(context.Background(), f.profile(), model.Str("wrong"))
	e = apperr.From(err)
	eq(t, e.Kind, apperr.Connection)
	eq(t, e.Code, "WRONGPASS")
	eq(t, e.Message, "Invalid username or password.")

	// A password is required and none was given.
	f = newFake(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "-NOAUTH HELLO must be called with the client already authenticated\r\n"
		case "AUTH":
			return "-ERR should not be sent\r\n"
		case "CLIENT", "INFO", "ACL", "SELECT":
			return "-NOAUTH Authentication required.\r\n"
		}
		return ""
	})
	_, err = Connect(context.Background(), f.profile(), nil)
	e = apperr.From(err)
	eq(t, e.Kind, apperr.Connection)
	eq(t, e.Code, "NOAUTH")

	p = f.profile()
	p.Database = "x"
	_, err = Connect(context.Background(), p, nil)
	eq(t, apperr.From(err).Kind, apperr.Invalid)

	// Nobody listening.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	p.Database = ""
	p.Port = uint16(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	_, err = Connect(context.Background(), p, nil)
	eq(t, apperr.From(err).Kind, apperr.Connection)
}

func TestFakePreferFallsBackToPlain(t *testing.T) {
	f := newFake(t, nil)
	p := f.profile()
	p.SslMode = model.SslPrefer
	p.Database = "2"
	started := time.Now()
	s := connectFake(t, f, p, nil)
	if time.Since(started) > 10*time.Second {
		t.Fatalf("prefer took %v", time.Since(started))
	}
	eq(t, *s.CurrentSchema(), "db2")
	eq(t, first(run(t, s, "PING")), "PONG")
}

// waitBlocked waits until the fake server holds a blocking command.
func waitBlocked(t *testing.T, f *fakeServer) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.blocked.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the command never blocked")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFakeCancelsABlockingCommand(t *testing.T) {
	f := newFake(t, func(args []string) string {
		if strings.ToUpper(args[0]) == "DEBUG" {
			time.Sleep(500 * time.Millisecond)
			return "+OK\r\n"
		}
		return ""
	})
	s := connectFake(t, f, f.profile(), nil)

	// Nothing running: nothing to do.
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "BLPOP lq:never 30", MaxRows: 10})
		done <- err
	}()
	waitBlocked(t, f)
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := apperr.From(<-done)
	eq(t, e.Kind, apperr.Cancelled)
	eq(t, e.Code, "UNBLOCKED")
	eq(t, f.hasCommand("CLIENT UNBLOCK 7 ERROR"), true)
	eq(t, first(run(t, s, "PING")), "PONG")

	// Cancelling the context interrupts the command too.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, err := s.Execute(ctx, model.ExecRequest{SQL: "BLPOP lq:never 30", MaxRows: 10})
		done <- err
	}()
	waitBlocked(t, f)
	cancel()
	e = apperr.From(<-done)
	eq(t, e.Kind, apperr.Cancelled)
	eq(t, e.Code, "UNBLOCKED")

	// A command that does not block cannot be interrupted.
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "DEBUG SLEEP 0.5", MaxRows: 10})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !s.busy.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	e = apperr.From(s.Cancel(context.Background()))
	if e == nil || e.Kind != apperr.Invalid || e.Message != notBlocking {
		t.Fatalf("cancel of a non-blocking command: %v", e)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// A cancelled context stops before sending.
	_, err := s.Execute(ctx, model.ExecRequest{SQL: "PING"})
	eq(t, apperr.From(err).Kind, apperr.Cancelled)
}

func TestFakeCloseInterruptsACommand(t *testing.T) {
	f := newFake(t, nil)
	s, err := Connect(context.Background(), f.profile(), nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Execute(context.Background(), model.ExecRequest{SQL: "BLPOP lq:never 30", MaxRows: 10})
		done <- err
	}()
	waitBlocked(t, f)
	started := time.Now()
	_ = s.Close()
	err = <-done
	if err == nil || time.Since(started) > 5*time.Second {
		t.Fatalf("close: %v after %v", err, time.Since(started))
	}
	eq(t, apperr.From(err).Kind, apperr.Connection)
	eq(t, s.TxState().InTransaction, false)
}
