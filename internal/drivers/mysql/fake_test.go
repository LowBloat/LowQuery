package mysql

// A scripted MySQL server for tests without a real one. It speaks enough of
// the protocol for go-sql-driver's handshake (mysql_native_password, no TLS)
// and answers commands through a handler, recording each one.

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	nullValue  = "\x00NULL"
	fakeConnID = 7
)

type fakeCol struct {
	schema, table, orgTable, name, orgName string
	typ                                    byte
	charset                                uint16
	flags                                  uint16
}

// expr is a result column without a source table.
func expr(name string, typ byte) fakeCol {
	return fakeCol{name: name, typ: typ, charset: 33}
}

// tcol is a column of table app.t.
func tcol(alias, column string, typ byte) fakeCol {
	return fakeCol{schema: "app", table: "t", orgTable: "t", name: alias, orgName: column, typ: typ, charset: 33}
}

type fakeServer struct {
	t            *testing.T
	ln           net.Listener
	deprecateEOF bool
	// MariaDB: no CLIENT_MYSQL flag, extended capabilities with the
	// metadata cache, and a metadata_follows byte in result headers.
	mariadb   atomic.Bool
	authError atomic.Bool
	handle    func(c *fakeConn, sql string)

	mu       sync.Mutex
	commands []string
	killed   chan struct{}
	quit     chan struct{}
}

func newFakeServer(t *testing.T, deprecateEOF bool, handle func(c *fakeConn, sql string)) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{t: t, ln: ln, deprecateEOF: deprecateEOF, handle: handle,
		killed: make(chan struct{}, 4), quit: make(chan struct{}, 4)}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *fakeServer) port() uint16 {
	return uint16(s.ln.Addr().(*net.TCPAddr).Port)
}

func (s *fakeServer) record(cmd string) {
	s.mu.Lock()
	s.commands = append(s.commands, cmd)
	s.mu.Unlock()
}

// take returns the commands received since the last call.
func (s *fakeServer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.commands
	s.commands = nil
	return out
}

type fakeConn struct {
	s      *fakeServer
	nc     net.Conn
	r      *bufio.Reader
	seq    byte
	status uint16
	// SQL of each prepared statement, by id.
	stmts map[uint32]string
}

func (c *fakeConn) read() ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
	c.seq = hdr[3] + 1
	data := make([]byte, n)
	_, err := io.ReadFull(c.r, data)
	return data, err
}

func (c *fakeConn) send(payload []byte) {
	n := len(payload)
	out := append([]byte{byte(n), byte(n >> 8), byte(n >> 16), c.seq}, payload...)
	c.seq++
	_, _ = c.nc.Write(out)
}

func lenencStr(b []byte, s string) []byte {
	b = appendLenenc(b, uint64(len(s)))
	return append(b, s...)
}

func (c *fakeConn) ok(affected uint64, info string, more bool) {
	status := c.status
	if more {
		status |= statusMoreResults
	}
	p := []byte{pktOK}
	p = appendLenenc(p, affected)
	p = appendLenenc(p, 0)
	p = binary.LittleEndian.AppendUint16(p, status)
	p = binary.LittleEndian.AppendUint16(p, 0)
	c.send(append(p, info...))
}

func (c *fakeConn) fail(code uint16, state, message string) {
	p := []byte{pktERR}
	p = binary.LittleEndian.AppendUint16(p, code)
	p = append(p, '#')
	p = append(p, state...)
	c.send(append(p, message...))
}

func (c *fakeConn) columns(cols []fakeCol) {
	header := appendLenenc(nil, uint64(len(cols)))
	if c.s.mariadb.Load() {
		header = append(header, 1) // metadata follows
	}
	c.send(header)
	c.definitions(cols)
}

// definitions sends column definitions, then EOF when the client still
// expects one.
func (c *fakeConn) definitions(cols []fakeCol) {
	for _, col := range cols {
		p := lenencStr(nil, "def")
		for _, s := range []string{col.schema, col.table, col.orgTable, col.name, col.orgName} {
			p = lenencStr(p, s)
		}
		p = append(p, 0x0c)
		p = binary.LittleEndian.AppendUint16(p, col.charset)
		p = binary.LittleEndian.AppendUint32(p, 255)
		p = append(p, col.typ)
		p = binary.LittleEndian.AppendUint16(p, col.flags)
		p = append(p, 0, 0, 0)
		c.send(p)
	}
	if !c.s.deprecateEOF {
		c.eof(0, false)
	}
}

func (c *fakeConn) eof(warnings uint16, more bool) {
	status := c.status
	if more {
		status |= statusMoreResults
	}
	if c.s.deprecateEOF {
		p := []byte{pktEOF, 0, 0}
		p = binary.LittleEndian.AppendUint16(p, status)
		c.send(binary.LittleEndian.AppendUint16(p, warnings))
		return
	}
	p := []byte{pktEOF}
	p = binary.LittleEndian.AppendUint16(p, warnings)
	c.send(binary.LittleEndian.AppendUint16(p, status))
}

// result sends a text result set; nullValue is NULL.
func (c *fakeConn) result(cols []fakeCol, rows [][]string, warnings uint16, more bool) {
	c.columns(cols)
	for _, r := range rows {
		var p []byte
		for _, v := range r {
			if v == nullValue {
				p = append(p, 0xfb)
			} else {
				p = lenencStr(p, v)
			}
		}
		c.send(p)
	}
	c.eof(warnings, more)
}

func (s *fakeServer) serve(nc net.Conn) {
	defer func() { _ = nc.Close() }()
	c := &fakeConn{s: s, nc: nc, r: bufio.NewReader(nc), status: statusAutocommit, stmts: map[uint32]string{}}
	caps := uint32(4 | 8 | 0x200 | 0x2000 | 0x8000 | 0x10000 | 0x20000 | 0x40000 | 0x80000 | 0x100000 | 0x200000)
	if s.deprecateEOF {
		caps |= capDeprecateEOF
	}
	g := []byte{10}
	g = append(g, "8.4.2-fake\x00"...)
	g = binary.LittleEndian.AppendUint32(g, fakeConnID)
	g = append(g, "abcdefgh"...)
	g = append(g, 0)
	g = binary.LittleEndian.AppendUint16(g, uint16(caps))
	g = append(g, 45)
	g = binary.LittleEndian.AppendUint16(g, statusAutocommit)
	g = binary.LittleEndian.AppendUint16(g, uint16(caps>>16))
	g = append(g, 21)
	g = append(g, make([]byte, 6)...)
	if s.mariadb.Load() {
		g = binary.LittleEndian.AppendUint32(g, extCacheMetadata)
	} else {
		g = append(g, 0, 0, 0, 0)
	}
	g = append(g, "ijklmnopqrst\x00"...)
	g = append(g, "mysql_native_password\x00"...)
	c.seq = 0
	c.send(g)
	if _, err := c.read(); err != nil {
		return
	}
	if s.authError.Load() {
		c.fail(1045, "28000", "Access denied for user 'x'@'localhost' (using password: YES)")
		return
	}
	c.ok(0, "", false)

	for {
		data, err := c.read()
		if err != nil || len(data) == 0 {
			return
		}
		switch data[0] {
		case 0x01:
			s.record("QUIT")
			s.quit <- struct{}{}
			return
		case comQuery:
			sql := string(data[1:])
			if strings.HasPrefix(sql, "KILL QUERY ") {
				s.record(sql)
				c.ok(0, "", false)
				s.killed <- struct{}{}
				continue
			}
			s.record(sql)
			s.handle(c, sql)
		case comStmtPrepare:
			sql := string(data[1:])
			s.record("PREPARE " + sql)
			id := uint32(len(c.stmts) + 1)
			c.stmts[id] = sql
			params := strings.Count(sql, "?")
			p := []byte{pktOK}
			p = binary.LittleEndian.AppendUint32(p, id)
			p = binary.LittleEndian.AppendUint16(p, 0)
			p = binary.LittleEndian.AppendUint16(p, uint16(params))
			c.send(append(p, 0, 0, 0))
			if params > 0 {
				p := make([]fakeCol, params)
				for i := range p {
					p[i] = expr("?", typeVarString)
				}
				c.definitions(p)
			}
		case comStmtExecute:
			id := binary.LittleEndian.Uint32(data[1:5])
			sql := c.stmts[id]
			params := decodeParams(data[10:], strings.Count(sql, "?"))
			s.record("EXECUTE " + strings.Join(params, ", "))
			s.handle(c, "EXECUTE "+sql+" ["+strings.Join(params, ", ")+"]")
		case comStmtClose:
			s.record("CLOSE " + strconv.Itoa(int(binary.LittleEndian.Uint32(data[1:5]))))
		default:
			c.fail(1047, "08S01", "Unknown command")
		}
	}
}

// decodeParams reads the parameters of COM_STMT_EXECUTE as text: NULL,
// strings and unsigned integers.
func decodeParams(b []byte, n int) []string {
	if n == 0 {
		return nil
	}
	nulls := b[:(n+7)/8]
	pos := len(nulls) + 1
	types := b[pos : pos+2*n]
	pos += 2 * n
	out := make([]string, n)
	for i := range out {
		switch {
		case nulls[i/8]&(1<<(i%8)) != 0:
			out[i] = "NULL"
		case types[2*i] == typeLongLong:
			out[i] = strconv.FormatUint(binary.LittleEndian.Uint64(b[pos:]), 10) + "u"
			pos += 8
		default:
			v, _, m := readLenencBytes(b[pos:])
			out[i] = strconv.Quote(string(v))
			pos += m
		}
	}
	return out
}

// countResult sends the binary result of SELECT COUNT(*).
func (c *fakeConn) countResult(n uint64) {
	c.columns([]fakeCol{{name: "COUNT(*)", typ: typeLongLong, charset: 63}})
	p := []byte{0, 0}
	c.send(binary.LittleEndian.AppendUint64(p, n))
	c.eof(0, false)
}

// waitFor waits for a signal from the server.
func waitFor(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	if !signalled(ch) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// signalled waits for a signal; usable from the server's goroutines.
func signalled(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(10 * time.Second):
		return false
	}
}
