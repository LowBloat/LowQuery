package clickhouse

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LowBloat/LowQuery/internal/apperr"
)

// Error codes the session acts on (src/Common/ErrorCodes.cpp).
const (
	codeUnknownDatabase     = 81
	codeUnknownSetting      = 115
	codeReadonly            = 164
	codeUnknownUser         = 192
	codeWrongPassword       = 193
	codeRequiredPassword    = 194
	codeSessionNotFound     = 372
	codeSessionLocked       = 373
	codeQueryCancelled      = 394
	codeConstraintViolation = 452
	codeAuthFailed          = 516
)

// authError is the code the interface treats as a failed sign-in.
const authError = "AuthenticationError"

var (
	// "Code: 62. DB::Exception: ..." or, before 20.12,
	// "Code: 62, e.displayText() = DB::Exception: ...".
	errorHead = regexp.MustCompile(`^Code: (\d+)(?:\.|, e\.displayText\(\) =) (?:DB::[A-Za-z:]*Exception: )?`)
	// "... (SYNTAX_ERROR) (version 25.8.1.1 (official build))"
	errorVersion = regexp.MustCompile(`\s*\(version [^()]*(?:\([^()]*\))?\)\s*$`)
	errorName    = regexp.MustCompile(`\s*\(([A-Z][A-Z0-9_]+)\)\s*$`)
	failedAt     = regexp.MustCompile(`failed at position (\d+)`)
)

// chError is a server error with its number, before it becomes the app's.
type chError struct {
	app    *apperr.Error
	number int
}

func (e *chError) Error() string { return e.app.Error() }
func (e *chError) Unwrap() error { return e.app }

// numberOf is the ClickHouse error code of err, or 0.
func numberOf(err error) int {
	var e *chError
	if errors.As(err, &e) {
		return e.number
	}
	return 0
}

// serverError reads the text of a ClickHouse exception. sql is the statement
// as the user wrote it, for the position of syntax errors.
func serverError(body, sql string) error {
	text := strings.TrimSpace(body)
	m := errorHead.FindStringSubmatch(text)
	if m == nil {
		if text == "" {
			text = "The server answered without an explanation."
		}
		// The page of a proxy, say.
		if r := []rune(text); len(r) > 2000 {
			text = string(r[:2000]) + "…"
		}
		return apperr.New(apperr.Connection, text)
	}
	number, _ := strconv.Atoi(m[1])
	text = text[len(m[0]):]
	text = errorVersion.ReplaceAllString(text, "")
	name := ""
	if n := errorName.FindStringSubmatch(text); n != nil {
		name = n[1]
		text = errorName.ReplaceAllString(text, "")
	}
	e := apperr.New(apperr.Database, text)
	e.Code = strings.TrimSpace(m[1] + " " + name)
	switch number {
	case codeAuthFailed, codeUnknownUser, codeWrongPassword, codeRequiredPassword:
		e.Kind = apperr.Connection
		e.Code = authError
	case codeQueryCancelled:
		return &chError{apperr.CancelledErr(), number}
	}
	// Syntax errors list every token the parser would take, often longer
	// than the screen.
	if i := strings.Index(e.Message, " Expected one of: "); i > 0 {
		e.Detail = strings.TrimSpace(e.Message[i:])
		e.Message = strings.TrimSpace(e.Message[:i])
	}
	if p := failedAt.FindStringSubmatch(text); p != nil && sql != "" {
		// 1-based, in bytes.
		if at, err := strconv.Atoi(p[1]); err == nil && at >= 1 && at-1 <= len(sql) {
			pos := utf8.RuneCountInString(sql[:at-1])
			e.Position = &pos
		}
	}
	return &chError{e, number}
}

// answerError reads the body of a failed response. Rows the server had ready
// when the query failed may come before the error.
func answerError(body, tag, sql string) error {
	if mark := exceptionMark + "\r\n" + tag + "\r\n"; tag != "" {
		if i := strings.LastIndex(body, mark); i >= 0 {
			return serverError(markedMessage(body[i+len(mark):], tag), sql)
		}
	}
	if !errorHead.MatchString(strings.TrimSpace(body)) {
		if all := legacyException.FindAllStringIndex(body, -1); all != nil {
			body = body[all[len(all)-1][0]:]
		}
	}
	return serverError(body, sql)
}

// markedMessage is the message of an error block, whose last lines hold its
// length and the tag again.
func markedMessage(block, tag string) string {
	if i := strings.LastIndex(block, " "+tag); i >= 0 {
		block = block[:i]
		if j := strings.LastIndexByte(block, '\n'); j >= 0 {
			block = block[:j]
		}
	}
	return block
}

// fail maps an error of a call made with ctx; a stopped call is cancelled.
func fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return apperr.CancelledErr()
	}
	var e *apperr.Error
	if errors.As(err, &e) {
		return e
	}
	return apperr.New(apperr.Connection, "The connection to the server was lost: "+err.Error())
}
