// Package apperr is the error every command returns. It is serialized as an
// object so the interface can highlight the error position in the editor and
// show the database's native code (SQLSTATE on PostgreSQL, ORA-NNNNN on
// Oracle).
package apperr

import (
	"errors"
	"fmt"
)

type Kind string

const (
	// Error returned by the server while executing SQL.
	Database Kind = "database"
	// Network failure, authentication failure or closed session.
	Connection Kind = "connection"
	// The profile has no saved password and none was provided.
	PasswordRequired Kind = "password_required"
	NotFound         Kind = "not_found"
	Cancelled        Kind = "cancelled"
	Invalid          Kind = "invalid"
	Internal         Kind = "internal"
)

type Error struct {
	Kind    Kind   `json:"kind"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	// Position (0-based, in characters) within the executed SQL.
	Position *int   `json:"position,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

func (e *Error) Error() string {
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

func New(kind Kind, message string) *Error { return &Error{Kind: kind, Message: message} }

func Newf(kind Kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

func Internalf(format string, args ...any) *Error { return Newf(Internal, format, args...) }
func Invalidf(format string, args ...any) *Error  { return Newf(Invalid, format, args...) }
func NotFoundf(format string, args ...any) *Error { return Newf(NotFound, format, args...) }
func Connectionf(format string, args ...any) *Error {
	return Newf(Connection, format, args...)
}

// CancelledErr is what a stopped query or job reports.
func CancelledErr() *Error { return New(Cancelled, "Cancelled.") }

// From returns err as an *Error, wrapping any other error as internal.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return New(Internal, err.Error())
}
