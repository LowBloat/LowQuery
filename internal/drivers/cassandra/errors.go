package cassandra

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"unicode/utf8"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// codeNames are the server's error codes, named as the Rust driver named
// them (the interface treats AuthenticationError as an authentication
// failure).
var codeNames = map[int]string{
	gocql.ErrCodeServer:          "ServerError",
	gocql.ErrCodeProtocol:        "ProtocolError",
	gocql.ErrCodeCredentials:     "AuthenticationError",
	gocql.ErrCodeUnavailable:     "Unavailable",
	gocql.ErrCodeOverloaded:      "Overloaded",
	gocql.ErrCodeBootstrapping:   "IsBootstrapping",
	gocql.ErrCodeTruncate:        "TruncateError",
	gocql.ErrCodeWriteTimeout:    "WriteTimeout",
	gocql.ErrCodeReadTimeout:     "ReadTimeout",
	gocql.ErrCodeReadFailure:     "ReadFailure",
	gocql.ErrCodeFunctionFailure: "FunctionFailure",
	gocql.ErrCodeWriteFailure:    "WriteFailure",
	gocql.ErrCodeSyntax:          "SyntaxError",
	gocql.ErrCodeUnauthorized:    "Unauthorized",
	gocql.ErrCodeInvalid:         "Invalid",
	gocql.ErrCodeConfig:          "ConfigError",
	gocql.ErrCodeAlreadyExists:   "AlreadyExists",
	gocql.ErrCodeUnprepared:      "Unprepared",
}

const noNodeMessage = "No node accepts requests. If a local datacenter is set, check its name: only its nodes are used."

// isAuthText says whether a connection error is an authentication failure.
// gocql keeps only the text of the server's error when it fails to connect
// ("Provided username x and/or password are incorrect").
func isAuthText(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, "authenticat") || strings.Contains(t, "credentials") ||
		strings.Contains(t, "and/or password")
}

func connectError(err error) *apperr.Error {
	text := err.Error()
	if errors.Is(err, gocql.ErrNoHosts) {
		text = "Enter at least one contact point."
	}
	e := apperr.New(apperr.Connection, text)
	var re gocql.RequestError
	if isAuthText(text) || (errors.As(err, &re) && re.Code() == gocql.ErrCodeCredentials) {
		e.Code = "AuthenticationError"
	}
	return e
}

// mapError turns a driver error into the app's error. sql is the
// statement as the user wrote it, for the position of syntax errors.
func mapError(err error, sql string) *apperr.Error {
	var e *apperr.Error
	if errors.As(err, &e) {
		return e
	}
	var re gocql.RequestError
	if errors.As(err, &re) {
		return dbError(re.Code(), re.Message(), sql)
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return apperr.CancelledErr()
	case errors.Is(err, gocql.ErrNoConnections):
		return apperr.New(apperr.Connection, noNodeMessage)
	case errors.Is(err, gocql.ErrSessionClosed), errors.Is(err, gocql.ErrConnectionClosed),
		errors.Is(err, gocql.ErrNoStreams), errors.Is(err, gocql.ErrTooManyTimeouts),
		errors.Is(err, gocql.ErrTimeoutNoResponse), errors.Is(err, io.EOF),
		errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return apperr.New(apperr.Connection, err.Error())
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return apperr.New(apperr.Connection, err.Error())
	}
	return apperr.New(apperr.Database, err.Error())
}

func dbError(code int, message, sql string) *apperr.Error {
	name, ok := codeNames[code]
	if !ok {
		name = "Other"
	}
	kind := apperr.Database
	if code == gocql.ErrCodeCredentials {
		kind = apperr.Connection
	}
	if code == gocql.ErrCodeSyntax {
		message = unprefixed(message)
	}
	e := apperr.New(kind, message)
	e.Code = name
	if code == gocql.ErrCodeSyntax && sql != "" {
		if p, ok := errorPosition(sql, message); ok {
			e.Position = &p
		}
	}
	return e
}

// unprefixed moves the column of "line 1:N" back over the comment every
// statement is sent behind (see unprepared).
func unprefixed(message string) string {
	i := strings.Index(message, "line 1:")
	if i < 0 {
		return message
	}
	start := i + len("line 1:")
	end := start
	for end < len(message) && message[end] >= '0' && message[end] <= '9' {
		end++
	}
	col, err := strconv.Atoi(message[start:end])
	if err != nil {
		return message
	}
	col = max(col-len(unprepared), 0)
	return message[:start] + strconv.Itoa(col) + message[end:]
}

// errorPosition reads "line 1:7 no viable alternative at input ..." as a
// 0-based character offset into sql.
func errorPosition(sql, message string) (int, bool) {
	i := strings.Index(message, "line ")
	if i < 0 {
		return 0, false
	}
	rest := message[i+len("line "):]
	lineText, rest, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, false
	}
	line, err := strconv.Atoi(strings.TrimSpace(lineText))
	if err != nil || line < 1 {
		return 0, false
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	col, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	before := 0
	for n, l := range strings.Split(sql, "\n") {
		if n >= line-1 {
			break
		}
		before += utf8.RuneCountInString(l) + 1
	}
	return before + col, true
}
