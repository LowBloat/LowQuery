package mysql

// The command phase of the MySQL client/server protocol.
//
// go-sql-driver opens the connection: it dials, negotiates TLS and runs the
// authentication plugins. Its own command code then throws away what this
// driver needs: the origin of each result column (schema, original table
// and column), the server status flags, warning counts and the info text of
// OK packets. So once the handshake is done, the session takes over the
// driver's network connection and speaks the command phase itself; the
// driver only sends COM_QUIT when the session closes.

import (
	"bufio"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"reflect"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

const (
	comQuery       = 0x03
	comStmtPrepare = 0x16
	comStmtExecute = 0x17
	comStmtClose   = 0x19

	pktOK          = 0x00
	pktEOF         = 0xfe
	pktERR         = 0xff
	pktLocalInFile = 0xfb

	statusInTrans     = 0x0001
	statusAutocommit  = 0x0002
	statusMoreResults = 0x0008

	// CLIENT_DEPRECATE_EOF: result sets end with an OK packet, not EOF.
	capDeprecateEOF = 1 << 24
	// MARIADB_CLIENT_CACHE_METADATA (extended capability).
	extCacheMetadata = 1 << 4

	// Largest payload of one packet; longer payloads span several.
	maxPayload = 1<<24 - 1
)

// errClosed reports a connection lost in the middle of a command.
var errClosed = errors.New("connection closed")

// errMalformed reports a packet this client cannot read; the connection is
// out of step with the server afterwards.
var errMalformed = errors.New("malformed packet")

// serverError is an ERR packet.
type serverError struct {
	code    uint16
	state   string
	message string
}

func (e *serverError) Error() string {
	return strconv.Itoa(int(e.code)) + " (" + e.state + "): " + e.message
}

// column is a column definition of a result set.
type column struct {
	schema   string
	table    string // alias in the query
	orgTable string
	name     string // alias in the query
	orgName  string
	charset  uint16
	length   uint32
	typ      byte
	flags    uint16
	decimals byte
}

// okPacket is an OK packet, or the EOF packet that ends a result set.
type okPacket struct {
	affected uint64
	insertID uint64
	status   uint16
	warnings uint16
	info     string
}

// wire is one connection in the command phase.
type wire struct {
	nc  net.Conn
	r   *bufio.Reader
	seq byte

	deprecateEOF  bool
	cacheMetadata bool

	broken atomic.Bool
	// Status flags of the last OK or EOF packet of the current command;
	// hasStatus is false until one arrives (after an error there is none).
	status    uint16
	hasStatus bool
}

// takeOver returns the command-phase connection of a connection that
// go-sql-driver has just opened. It reads the driver's private fields; the
// layout is checked so a driver upgrade fails here and not on the wire.
func takeOver(dc driver.Conn) (*wire, error) {
	fail := func(what string) (*wire, error) {
		return nil, apperr.Internalf("Unsupported MySQL driver version (%s).", what)
	}
	v := reflect.ValueOf(dc)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return fail("connection type")
	}
	e := v.Elem()
	field := func(name string, kind reflect.Kind) (reflect.Value, bool) {
		f := e.FieldByName(name)
		return f, f.IsValid() && f.Kind() == kind
	}
	nc, ok := field("netConn", reflect.Interface)
	if !ok || nc.IsNil() {
		return fail("netConn")
	}
	caps, ok := field("capabilities", reflect.Uint32)
	if !ok {
		return fail("capabilities")
	}
	ext, ok := field("extCapabilities", reflect.Uint32)
	if !ok {
		return fail("extCapabilities")
	}
	compress, ok := field("compress", reflect.Bool)
	if !ok {
		return fail("compress")
	}
	if compress.Bool() {
		return fail("compression is on")
	}
	buf, ok := field("buf", reflect.Struct)
	if !ok {
		return fail("buf")
	}
	if pending := buf.FieldByName("buf"); !pending.IsValid() || pending.Kind() != reflect.Slice {
		return fail("buf.buf")
	} else if pending.Len() > 0 {
		return fail("unread data after the handshake")
	}
	// Unexported fields cannot be read through Interface; this reads the
	// interface value in place.
	conn, ok := reflect.NewAt(nc.Type(), nc.Addr().UnsafePointer()).Elem().Interface().(net.Conn)
	if !ok || conn == nil {
		return fail("netConn type")
	}
	return &wire{
		nc:            conn,
		r:             bufio.NewReaderSize(conn, 16*1024),
		deprecateEOF:  caps.Uint()&capDeprecateEOF != 0,
		cacheMetadata: ext.Uint()&extCacheMetadata != 0,
	}, nil
}

func (w *wire) isBroken() bool { return w.broken.Load() }

// fail marks the connection unusable after a network or protocol error.
func (w *wire) fail(err error) error {
	w.broken.Store(true)
	if errors.Is(err, errMalformed) {
		return err
	}
	return errClosed
}

// cut makes a blocked read or write fail now; the connection is lost.
func (w *wire) cut() {
	_ = w.nc.SetDeadline(time.Now())
}

func (w *wire) readPacket() ([]byte, error) {
	var payload []byte
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(w.r, hdr[:]); err != nil {
			return nil, w.fail(err)
		}
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		w.seq = hdr[3] + 1
		chunk := make([]byte, n)
		if _, err := io.ReadFull(w.r, chunk); err != nil {
			return nil, w.fail(err)
		}
		if payload == nil && n < maxPayload {
			return chunk, nil
		}
		payload = append(payload, chunk...)
		if n < maxPayload {
			return payload, nil
		}
	}
}

// writePacket sends a payload, split into packets of at most maxPayload
// bytes (a payload of exactly that size is followed by an empty packet).
func (w *wire) writePacket(payload []byte) error {
	for {
		n := min(len(payload), maxPayload)
		out := make([]byte, 4+n)
		out[0], out[1], out[2], out[3] = byte(n), byte(n>>8), byte(n>>16), w.seq
		copy(out[4:], payload[:n])
		w.seq++
		if _, err := w.nc.Write(out); err != nil {
			return w.fail(err)
		}
		payload = payload[n:]
		if n < maxPayload {
			return nil
		}
	}
}

// command starts a command: the payload's first byte is the command.
func (w *wire) command(payload []byte) error {
	if w.isBroken() {
		return errClosed
	}
	w.seq = 0
	return w.writePacket(payload)
}

// query sends COM_QUERY; the results are read through the response.
func (w *wire) query(sql string) (*response, error) {
	payload := make([]byte, 1+len(sql))
	payload[0] = comQuery
	copy(payload[1:], sql)
	w.hasStatus = false
	if err := w.command(payload); err != nil {
		return nil, err
	}
	return &response{w: w}, nil
}

// exec runs statements and returns the last OK packet.
func (w *wire) exec(sql string) (okPacket, error) {
	resp, err := w.query(sql)
	if err != nil {
		return okPacket{}, err
	}
	err = resp.drain()
	return resp.ok, err
}

// textRows runs statements and returns the rows of each result set that
// has columns, every value as text (nil is NULL).
func (w *wire) textRows(sql string) ([][][]*string, error) {
	resp, err := w.query(sql)
	if err != nil {
		return nil, err
	}
	return resp.collect()
}

// preparedStmt is a statement prepared with COM_STMT_PREPARE.
type preparedStmt struct {
	id      uint32
	params  int
	columns []column
}

func (w *wire) prepare(sql string) (*preparedStmt, error) {
	payload := make([]byte, 1+len(sql))
	payload[0] = comStmtPrepare
	copy(payload[1:], sql)
	if err := w.command(payload); err != nil {
		return nil, err
	}
	data, err := w.readPacket()
	if err != nil {
		return nil, err
	}
	if len(data) > 0 && data[0] == pktERR {
		return nil, parseErr(data)
	}
	if len(data) < 9 || data[0] != pktOK {
		return nil, w.fail(errMalformed)
	}
	st := &preparedStmt{
		id:     binary.LittleEndian.Uint32(data[1:5]),
		params: int(binary.LittleEndian.Uint16(data[7:9])),
	}
	columns := int(binary.LittleEndian.Uint16(data[5:7]))
	if st.params > 0 {
		if _, err := w.readColumns(st.params); err != nil {
			return nil, err
		}
	}
	if columns > 0 {
		if st.columns, err = w.readColumns(columns); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// readColumns reads n column definitions and the EOF packet after them
// when the server still sends one.
func (w *wire) readColumns(n int) ([]column, error) {
	cols := make([]column, n)
	for i := range cols {
		data, err := w.readPacket()
		if err != nil {
			return nil, err
		}
		c, ok := parseColumn(data)
		if !ok {
			return nil, w.fail(errMalformed)
		}
		cols[i] = c
	}
	if err := w.skipEOF(); err != nil {
		return nil, err
	}
	return cols, nil
}

func (w *wire) skipEOF() error {
	if w.deprecateEOF {
		return nil
	}
	_, err := w.readPacket()
	return err
}

// paramKind is the type a statement parameter is sent as.
type paramKind int

const (
	paramNull paramKind = iota
	// Text the server converts to the column type.
	paramText
	// BIGINT UNSIGNED.
	paramUint
)

type param struct {
	kind paramKind
	text string
	num  uint64
}

func textParam(s string) param { return param{kind: paramText, text: s} }
func uintParam(n uint64) param { return param{kind: paramUint, num: n} }
func (p param) String() string { // for test failure messages
	switch p.kind {
	case paramText:
		return strconv.Quote(p.text)
	case paramUint:
		return strconv.FormatUint(p.num, 10)
	}
	return "NULL"
}

// execute runs a prepared statement with COM_STMT_EXECUTE; rows arrive in
// the binary protocol.
func (w *wire) execute(st *preparedStmt, params []param) (*response, error) {
	if len(params) != st.params {
		return nil, apperr.Internalf("The statement has %d parameters, %d given.", st.params, len(params))
	}
	payload := []byte{comStmtExecute, 0, 0, 0, 0, 0, 1, 0, 0, 0}
	binary.LittleEndian.PutUint32(payload[1:5], st.id)
	if n := len(params); n > 0 {
		nulls := make([]byte, (n+7)/8)
		for i, p := range params {
			if p.kind == paramNull {
				nulls[i/8] |= 1 << (i % 8)
			}
		}
		payload = append(payload, nulls...)
		payload = append(payload, 1) // new parameters bound
		for _, p := range params {
			switch p.kind {
			case paramText:
				payload = append(payload, typeVarString, 0)
			case paramUint:
				payload = append(payload, typeLongLong, 0x80)
			default:
				payload = append(payload, typeNull, 0)
			}
		}
		for _, p := range params {
			switch p.kind {
			case paramText:
				payload = appendLenenc(payload, uint64(len(p.text)))
				payload = append(payload, p.text...)
			case paramUint:
				payload = binary.LittleEndian.AppendUint64(payload, p.num)
			}
		}
	}
	w.hasStatus = false
	if err := w.command(payload); err != nil {
		return nil, err
	}
	return &response{w: w, binary: true, stmtColumns: st.columns}, nil
}

// closeStmt frees a prepared statement; the server sends no answer.
func (w *wire) closeStmt(st *preparedStmt) {
	payload := []byte{comStmtClose, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(payload[1:], st.id)
	_ = w.command(payload)
}

// runPrepared prepares, executes and frees a statement. It returns the last
// OK packet and the rows of the result sets, as text.
func (w *wire) runPrepared(sql string, params []param) (okPacket, [][][]*string, error) {
	st, err := w.prepare(sql)
	if err != nil {
		return okPacket{}, nil, err
	}
	defer w.closeStmt(st)
	resp, err := w.execute(st, params)
	if err != nil {
		return okPacket{}, nil, err
	}
	sets, err := resp.collect()
	return resp.ok, sets, err
}

// response reads the results of one command: result sets with columns and
// rows, and OK packets of statements without rows.
type response struct {
	w      *wire
	binary bool
	// Columns of the prepared statement, for results whose metadata the
	// server leaves out (MariaDB metadata cache).
	stmtColumns []column

	// Columns of the current result; nil for an OK packet.
	columns []column
	// The OK packet of the current result, or the packet that ended its rows.
	ok okPacket

	started  bool
	inRows   bool
	more     bool
	finished bool
	// The server asked for a local file (LOAD DATA LOCAL INFILE); it was
	// refused with an empty file.
	localInfile bool
}

// setEnd records the packet that ends a result.
func (r *response) setEnd(ok okPacket) {
	r.ok = ok
	r.more = ok.status&statusMoreResults != 0
	r.w.status = ok.status
	r.w.hasStatus = true
}

// next moves to the next result, skipping the rest of the current one. It
// returns false when there are no more.
func (r *response) next() (bool, error) {
	if r.finished {
		return false, nil
	}
	for r.inRows {
		if _, err := r.row(); err != nil {
			return false, err
		}
	}
	if r.started && !r.more {
		r.finished = true
		return false, nil
	}
	r.started = true
	for {
		data, err := r.w.readPacket()
		if err != nil {
			r.finished = true
			return false, err
		}
		if len(data) == 0 {
			r.finished = true
			return false, r.w.fail(errMalformed)
		}
		switch data[0] {
		case pktOK:
			ok, valid := parseOK(data)
			if !valid {
				r.finished = true
				return false, r.w.fail(errMalformed)
			}
			r.columns = nil
			r.setEnd(ok)
			return true, nil
		case pktERR:
			r.finished = true
			return false, parseErr(data)
		case pktLocalInFile:
			r.localInfile = true
			if err := r.w.writePacket(nil); err != nil {
				r.finished = true
				return false, err
			}
			continue
		}
		count, _, n := readLenenc(data)
		if n == 0 || count == 0 || count > math.MaxUint16 {
			r.finished = true
			return false, r.w.fail(errMalformed)
		}
		follows := true
		if r.w.cacheMetadata {
			if n >= len(data) {
				r.finished = true
				return false, r.w.fail(errMalformed)
			}
			follows = data[n] == 1
		}
		if follows {
			cols, err := r.w.readColumns(int(count))
			if err != nil {
				r.finished = true
				return false, err
			}
			r.columns = cols
		} else {
			if len(r.stmtColumns) != int(count) {
				r.finished = true
				return false, r.w.fail(errMalformed)
			}
			if err := r.w.skipEOF(); err != nil {
				r.finished = true
				return false, err
			}
			r.columns = r.stmtColumns
		}
		r.inRows = true
		return true, nil
	}
}

// row returns the next row of the current result set, nil at its end.
// Values are the bytes the server sent (text protocol) or their text form
// (binary protocol); nil is NULL.
func (r *response) row() ([][]byte, error) {
	if !r.inRows {
		return nil, nil
	}
	data, err := r.w.readPacket()
	if err != nil {
		r.inRows, r.finished = false, true
		return nil, err
	}
	if len(data) == 0 {
		r.inRows, r.finished = false, true
		return nil, r.w.fail(errMalformed)
	}
	switch {
	case data[0] == pktERR:
		r.inRows, r.finished = false, true
		return nil, parseErr(data)
	case data[0] == pktEOF && len(data) < maxPayload && (r.w.deprecateEOF || len(data) < 9):
		r.inRows = false
		var ok okPacket
		var valid bool
		if r.w.deprecateEOF {
			ok, valid = parseOK(data)
		} else {
			ok, valid = parseEOF(data)
		}
		if !valid {
			r.finished = true
			return nil, r.w.fail(errMalformed)
		}
		r.setEnd(ok)
		return nil, nil
	}
	var values [][]byte
	var valid bool
	if r.binary {
		values, valid = parseBinaryRow(data, r.columns)
	} else {
		values, valid = parseTextRow(data, len(r.columns))
	}
	if !valid {
		r.inRows, r.finished = false, true
		return nil, r.w.fail(errMalformed)
	}
	return values, nil
}

// drain reads what is left of the response and returns its first error.
func (r *response) drain() error {
	for {
		more, err := r.next()
		if err != nil || !more {
			return err
		}
	}
}

// collect reads every result set with columns, values as text.
func (r *response) collect() ([][][]*string, error) {
	var sets [][][]*string
	for {
		more, err := r.next()
		if err != nil {
			return nil, err
		}
		if !more {
			return sets, nil
		}
		if r.columns == nil {
			continue
		}
		rows := [][]*string{}
		for {
			values, err := r.row()
			if err != nil {
				return nil, err
			}
			if values == nil {
				break
			}
			row := make([]*string, len(values))
			for i, v := range values {
				if v != nil {
					t := lossyText(v)
					row[i] = &t
				}
			}
			rows = append(rows, row)
		}
		sets = append(sets, rows)
	}
}

// readLenenc reads a length-encoded integer. n is the number of bytes
// read, 0 when malformed; null is the NULL marker of text rows.
func readLenenc(b []byte) (v uint64, null bool, n int) {
	if len(b) == 0 {
		return 0, false, 0
	}
	switch b[0] {
	case 0xfb:
		return 0, true, 1
	case 0xfc:
		if len(b) < 3 {
			return 0, false, 0
		}
		return uint64(binary.LittleEndian.Uint16(b[1:3])), false, 3
	case 0xfd:
		if len(b) < 4 {
			return 0, false, 0
		}
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16, false, 4
	case 0xfe:
		if len(b) < 9 {
			return 0, false, 0
		}
		return binary.LittleEndian.Uint64(b[1:9]), false, 9
	case 0xff:
		return 0, false, 0
	}
	return uint64(b[0]), false, 1
}

func appendLenenc(b []byte, v uint64) []byte {
	switch {
	case v < 0xfb:
		return append(b, byte(v))
	case v <= 0xffff:
		return append(b, 0xfc, byte(v), byte(v>>8))
	case v <= 0xffffff:
		return append(b, 0xfd, byte(v), byte(v>>8), byte(v>>16))
	}
	b = append(b, 0xfe)
	return binary.LittleEndian.AppendUint64(b, v)
}

// readLenencBytes reads a length-encoded string; n is 0 when malformed.
func readLenencBytes(b []byte) (s []byte, null bool, n int) {
	l, null, m := readLenenc(b)
	if m == 0 || null {
		return nil, null, m
	}
	if uint64(len(b)-m) < l {
		return nil, false, 0
	}
	end := m + int(l)
	return b[m:end:end], false, end
}

func parseColumn(data []byte) (column, bool) {
	var c column
	pos := 0
	text := func() (string, bool) {
		s, _, n := readLenencBytes(data[pos:])
		if n == 0 {
			return "", false
		}
		pos += n
		return string(s), true
	}
	var ok bool
	if _, ok = text(); !ok { // catalog
		return c, false
	}
	if c.schema, ok = text(); !ok {
		return c, false
	}
	if c.table, ok = text(); !ok {
		return c, false
	}
	if c.orgTable, ok = text(); !ok {
		return c, false
	}
	if c.name, ok = text(); !ok {
		return c, false
	}
	if c.orgName, ok = text(); !ok {
		return c, false
	}
	// Length of the fixed fields (0x0c), then charset, length, type, flags
	// and decimals.
	_, _, n := readLenenc(data[pos:])
	if n == 0 || len(data) < pos+n+10 {
		return c, false
	}
	pos += n
	c.charset = binary.LittleEndian.Uint16(data[pos:])
	c.length = binary.LittleEndian.Uint32(data[pos+2:])
	c.typ = data[pos+6]
	c.flags = binary.LittleEndian.Uint16(data[pos+7:])
	c.decimals = data[pos+9]
	return c, true
}

// parseOK reads an OK packet (header 0x00, or 0xfe when it ends rows).
func parseOK(data []byte) (okPacket, bool) {
	var ok okPacket
	pos := 1
	var n int
	if ok.affected, _, n = readLenenc(data[pos:]); n == 0 {
		return ok, false
	}
	pos += n
	if ok.insertID, _, n = readLenenc(data[pos:]); n == 0 {
		return ok, false
	}
	pos += n
	if len(data) < pos+4 {
		// Old servers may leave the status out of the last OK.
		return ok, len(data) == pos
	}
	ok.status = binary.LittleEndian.Uint16(data[pos:])
	ok.warnings = binary.LittleEndian.Uint16(data[pos+2:])
	ok.info = string(data[pos+4:])
	return ok, true
}

// parseEOF reads an EOF packet: warnings, then status flags.
func parseEOF(data []byte) (okPacket, bool) {
	var ok okPacket
	if len(data) >= 5 {
		ok.warnings = binary.LittleEndian.Uint16(data[1:])
		ok.status = binary.LittleEndian.Uint16(data[3:])
	}
	return ok, true
}

func parseErr(data []byte) error {
	e := &serverError{}
	if len(data) >= 3 {
		e.code = binary.LittleEndian.Uint16(data[1:3])
	}
	pos := 3
	if len(data) >= 9 && data[3] == '#' {
		e.state = string(data[4:9])
		pos = 9
	}
	if pos < len(data) {
		e.message = string(data[pos:])
	}
	return e
}

// parseTextRow reads a text-protocol row of n values.
func parseTextRow(data []byte, n int) ([][]byte, bool) {
	values := make([][]byte, n)
	pos := 0
	for i := range values {
		v, null, m := readLenencBytes(data[pos:])
		if m == 0 {
			return nil, false
		}
		pos += m
		if !null {
			if v == nil {
				v = []byte{}
			}
			values[i] = v
		}
	}
	return values, true
}

// parseBinaryRow reads a binary-protocol row and returns each value as
// text. Prepared statements here only read numbers and strings.
func parseBinaryRow(data []byte, cols []column) ([][]byte, bool) {
	nullBytes := (len(cols) + 7 + 2) / 8
	if len(data) < 1+nullBytes || data[0] != pktOK {
		return nil, false
	}
	nulls := data[1 : 1+nullBytes]
	pos := 1 + nullBytes
	values := make([][]byte, len(cols))
	for i, c := range cols {
		bit := i + 2
		if nulls[bit/8]&(1<<(bit%8)) != 0 {
			continue
		}
		unsigned := c.flags&flagUnsigned != 0
		fixed := func(size int) ([]byte, bool) {
			if len(data) < pos+size {
				return nil, false
			}
			b := data[pos : pos+size]
			pos += size
			return b, true
		}
		var text []byte
		switch c.typ {
		case typeTiny:
			b, ok := fixed(1)
			if !ok {
				return nil, false
			}
			text = formatInt(uint64(b[0]), int64(int8(b[0])), unsigned)
		case typeShort, typeYear:
			b, ok := fixed(2)
			if !ok {
				return nil, false
			}
			u := binary.LittleEndian.Uint16(b)
			text = formatInt(uint64(u), int64(int16(u)), unsigned)
		case typeLong, typeInt24:
			b, ok := fixed(4)
			if !ok {
				return nil, false
			}
			u := binary.LittleEndian.Uint32(b)
			text = formatInt(uint64(u), int64(int32(u)), unsigned)
		case typeLongLong:
			b, ok := fixed(8)
			if !ok {
				return nil, false
			}
			u := binary.LittleEndian.Uint64(b)
			text = formatInt(u, int64(u), unsigned)
		case typeFloat:
			b, ok := fixed(4)
			if !ok {
				return nil, false
			}
			text = []byte(formatFloat32(math.Float32frombits(binary.LittleEndian.Uint32(b))))
		case typeDouble:
			b, ok := fixed(8)
			if !ok {
				return nil, false
			}
			text = strconv.AppendFloat(nil, math.Float64frombits(binary.LittleEndian.Uint64(b)), 'g', -1, 64)
		case typeDate, typeDateTime, typeTimestamp, typeTime, typeNewDate,
			typeTimestamp2, typeDateTime2, typeTime2:
			// Not read by prepared statements here.
			return nil, false
		default:
			v, _, m := readLenencBytes(data[pos:])
			if m == 0 {
				return nil, false
			}
			pos += m
			text = v
			if text == nil {
				text = []byte{}
			}
		}
		values[i] = text
	}
	return values, true
}

func formatInt(u uint64, s int64, unsigned bool) []byte {
	if unsigned {
		return strconv.AppendUint(nil, u, 10)
	}
	return strconv.AppendInt(nil, s, 10)
}
