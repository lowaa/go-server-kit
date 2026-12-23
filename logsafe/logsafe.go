// Package logsafe writes errors without what they quote. A library's error
// often repeats what it was given: Postgres the value it refused, a mail
// server the address, a token endpoint its whole answer. Those are written as
// their codes, and the words an app wrapped around them are kept.
//
// A library's error is recognised by its type, so it has to be wrapped (%w):
// one already flattened into text (%v, err.Error()) looks like the app's own
// words, and is kept.
package logsafe

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/textproto"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/oauth2"
)

// Text is err's message with what libraries quote left out.
func Text(err error) string {
	return text(err)
}

// Error is err with Text for its message, for a boundary that writes an
// error's message where no Handler sees the error. errors.Is and errors.As
// still find what it wraps, whose own messages are as they were.
func Error(err error) error {
	if err == nil {
		return nil
	}
	return &safeError{msg: text(err), err: err}
}

type safeError struct {
	msg string
	err error
}

func (e *safeError) Error() string { return e.msg }
func (e *safeError) Unwrap() error { return e.err }

func text(err error) (s string) {
	if isNil(err) {
		return "<nil>"
	}
	// slog's own handlers survive an Error method that panics, so logging
	// through this package must too. The panic's value could quote anything.
	defer func() {
		if recover() != nil {
			s = fmt.Sprintf("%T: its Error method panicked", err)
		}
	}()
	if s, ok := known(err); ok {
		return s
	}
	msg := err.Error()
	causes := unwrap(err)
	for _, cause := range causes {
		if isNil(cause) {
			continue
		}
		was, safe := cause.Error(), text(cause)
		if was == safe {
			continue
		}
		if was == "" || !strings.Contains(msg, was) {
			// err puts its cause in words of its own, which may quote it.
			return reworded(err, causes)
		}
		// Every occurrence: an app can print the same error twice.
		msg = strings.ReplaceAll(msg, was, safe)
	}
	return msg
}

func reworded(err error, causes []error) string {
	safe := make([]string, len(causes))
	for i, cause := range causes {
		safe[i] = text(cause)
	}
	return fmt.Sprintf("%T: %s", err, strings.Join(safe, "; "))
}

func unwrap(err error) []error {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		return e.Unwrap()
	case interface{ Unwrap() error }:
		return []error{e.Unwrap()}
	}
	return nil
}

// isNil is also true of a nil pointer in a non-nil error, which most Error
// methods panic on.
func isNil(err error) bool {
	if err == nil {
		return true
	}
	v := reflect.ValueOf(err)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// known is the text of an error from a library that quotes its input. ok is
// false for any other error.
func known(err error) (s string, ok bool) {
	switch e := err.(type) {
	case *safeError:
		return e.msg, true
	case *pgconn.PgError:
		return postgresText(e), true
	case *pgconn.ParseConfigError:
		// pgx masks the password only as far as it can find it.
		return "postgres: invalid connection string", true
	case *textproto.Error:
		return "smtp: reply " + strconv.Itoa(e.Code), true
	case textproto.ProtocolError:
		return "malformed reply", true
	case *oauth2.RetrieveError:
		return oauth2Text(e), true
	case *url.Error:
		return urlText(e), true
	case *strconv.NumError:
		return "strconv." + e.Func + ": " + text(e.Err), true
	case *json.UnmarshalTypeError:
		// Value has a number's digits after its kind, and Field has map keys.
		kind, _, _ := strings.Cut(e.Value, " ")
		return fmt.Sprintf("json: cannot unmarshal %s into Go value of type %v at offset %d", kind, e.Type, e.Offset), true
	case *time.ParseError:
		return "time: value does not parse as " + strconv.Quote(e.Layout), true
	}
	if isPgxEncodeError(err) {
		return "postgres: unable to encode an argument", true
	}
	return "", false
}

func postgresText(e *pgconn.PgError) string {
	s := "postgres: SQLSTATE " + e.Code
	for _, n := range []struct{ what, name string }{
		{"constraint", e.ConstraintName}, {"table", e.TableName}, {"column", e.ColumnName},
	} {
		if n.name != "" {
			s += ", " + n.what + " " + n.name
		}
	}
	return s
}

// isPgxEncodeError recognises pgx's refusal to send an argument, which prints
// the argument, by its words: it has no type of its own.
func isPgxEncodeError(err error) bool {
	msg := err.Error()
	return strings.HasPrefix(msg, "unable to encode ") && strings.Contains(msg, " format for ") && errors.Unwrap(err) != nil
}

// oauth2Codes are the error codes a token endpoint may answer with, from the
// OAuth and OpenID Connect specifications. The server chooses what it sends,
// so any other could be a name or an account.
var oauth2Codes = []string{
	"invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "invalid_scope",
	"access_denied", "server_error", "temporarily_unavailable",
	"interaction_required", "login_required", "consent_required",
	"authorization_pending", "slow_down", "expired_token",
	"invalid_target", "invalid_dpop_proof", "use_dpop_nonce",
}

func oauth2Text(e *oauth2.RetrieveError) string {
	s := "oauth2: token request refused"
	if e.Response != nil {
		s += ": status " + strconv.Itoa(e.Response.StatusCode)
	}
	switch {
	case slices.Contains(oauth2Codes, e.ErrorCode):
		s += ": " + e.ErrorCode
	case e.ErrorCode != "":
		s += ": unregistered error code"
	}
	return s
}

func urlText(e *url.Error) string {
	u, err := url.Parse(e.URL)
	if err != nil {
		// The cause is then the parser's, and quotes the part it refused,
		// which can be a piece of a password.
		return e.Op + ": invalid URL"
	}
	bare := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	// Quoted as url.Error does, for a log rule that redacts quoted text.
	return e.Op + " " + strconv.Quote(bare.String()) + ": " + text(e.Err)
}
