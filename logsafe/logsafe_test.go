package logsafe_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/lowaa/go-server-kit/logsafe"
)

// canary is what the library was given, which no text may repeat.
const canary = "olive@example.com"

func refusal() *textproto.Error {
	return &textproto.Error{Code: 550, Msg: "<" + canary + ">: user unknown"}
}

func TestTextWritesALibrarysErrorByItsCodes(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"postgres": {
			&pgconn.PgError{
				Severity: "ERROR", Code: "23505", Message: canary, Detail: "Key (email)=(" + canary + ") already exists.",
				ConstraintName: "person_email_key", TableName: "person", ColumnName: "email",
			},
			"postgres: SQLSTATE 23505, constraint person_email_key, table person, column email",
		},
		"postgres, no names": {
			&pgconn.PgError{Code: "22P02", Message: `invalid input syntax for type uuid: "` + canary + `"`},
			"postgres: SQLSTATE 22P02",
		},
		"smtp":           {refusal(), "smtp: reply 550"},
		"smtp malformed": {textproto.ProtocolError("short response: " + canary), "malformed reply"},
		"oauth2": {
			&oauth2.RetrieveError{
				Response: &http.Response{StatusCode: http.StatusBadRequest}, Body: []byte(canary),
				ErrorCode: "invalid_grant", ErrorDescription: "no grant for " + canary, ErrorURI: "https://id.example.com/" + canary,
			},
			"oauth2: token request refused: status 400: invalid_grant",
		},
		"oauth2, a code of the server's own": {
			&oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusForbidden}, ErrorCode: "olive"},
			"oauth2: token request refused: status 403: unregistered error code",
		},
		"oauth2, no response": {&oauth2.RetrieveError{Body: []byte(canary)}, "oauth2: token request refused"},
		"url": {
			&url.Error{Op: "Post", URL: "https://olive%40example.com:pw@id.example.com/token?hint=" + canary + "#" + canary, Err: errors.New("refused")},
			`Post "https://id.example.com/token": refused`,
		},
		"url, opaque": {
			&url.Error{Op: "Get", URL: "mailto:" + canary, Err: errors.New("unsupported")},
			`Get "mailto:": unsupported`,
		},
		"url, its cause quotes too": {
			&url.Error{Op: "Get", URL: "https://example.com/", Err: refusal()},
			`Get "https://example.com/": smtp: reply 550`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := logsafe.Text(tc.err)
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, canary)
		})
	}
}

// These come from the libraries themselves, so an upgrade that words or types
// an error differently fails here.
func TestTextOfWhatLibrariesReturn(t *testing.T) {
	encode := func() error {
		_, err := pgtype.NewMap().Encode(pgtype.UUIDOID, pgtype.BinaryFormatCode, canary, nil)
		return err
	}
	parseDSN := func() error {
		_, err := pgx.ParseConfig("host=h port=x password = olive")
		return err
	}
	parseURL := func() error {
		raw := "https://h:" + strings.ToLower("OLIVE") + "/"
		_, err := url.Parse(raw)
		return err
	}
	atoi := func() error {
		_, err := strconv.Atoi(canary)
		return err
	}
	parseTime := func() error {
		_, err := time.Parse(time.DateOnly, canary)
		return err
	}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"pgx argument":          {fmt.Errorf("failed to encode args[0]: %w", encode()), "failed to encode args[0]: postgres: unable to encode an argument"},
		"pgx connection string": {parseDSN(), "postgres: invalid connection string"},
		"url":                   {parseURL(), "parse: invalid URL"},
		"strconv":               {atoi(), "strconv.Atoi: invalid syntax"},
		"time":                  {parseTime(), `time: value does not parse as "2006-01-02"`},
		"json number": {
			json.Unmarshal([]byte(`{"olive":8642.5}`), &map[string]int{}),
			"json: cannot unmarshal number into Go value of type int at offset 15",
		},
		"json string": {
			json.Unmarshal([]byte(`{"olive":"x"}`), &map[string]int{}),
			"json: cannot unmarshal string into Go value of type int at offset 12",
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, tc.err)
			require.Regexp(t, "olive|8642", tc.err.Error(), "the case no longer quotes anything")
			assert.Equal(t, tc.want, logsafe.Text(tc.err))
		})
	}
}

func TestTextKeepsTheWordsAround(t *testing.T) {
	refused := refusal()
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"nothing quoted":   {fmt.Errorf("job 7: %w", errors.New("lease lost")), "job 7: lease lost"},
		"the app's quotes": {errors.New(`no plan named "gold"`), `no plan named "gold"`},
		"wrapped twice":    {fmt.Errorf("signup: %w", fmt.Errorf("send: %w", refused)), "signup: send: smtp: reply 550"},
		"words after":      {fmt.Errorf("send (%w), giving up", refused), "send (smtp: reply 550), giving up"},
		"printed twice":    {fmt.Errorf("%s: %w", refused.Error(), refused), "smtp: reply 550: smtp: reply 550"},
		"two causes":       {fmt.Errorf("%w, then %w", refused, &pgconn.PgError{Code: "22P02", Message: canary}), "smtp: reply 550, then postgres: SQLSTATE 22P02"},
		"joined":           {errors.Join(errors.New("rollback"), refused), "rollback\nsmtp: reply 550"},
		"one cause's text inside another's": {
			errors.Join(textproto.ProtocolError(canary), refused), "*errors.joinError: malformed reply; smtp: reply 550",
		},
		"reworded":       {&custom{msg: strconv.Quote(refused.Error() + "\n"), cause: refused}, "*logsafe_test.custom: smtp: reply 550"},
		"an empty cause": {&custom{msg: canary, cause: textproto.ProtocolError("")}, "*logsafe_test.custom: malformed reply"},
		"no cause":       {&custom{msg: "stopped"}, "stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			got := logsafe.Text(tc.err)
			assert.Equal(t, tc.want, got)
			assert.NotContains(t, got, canary)
		})
	}
}

type custom struct {
	msg   string
	cause error
}

func (e *custom) Error() string { return e.msg }
func (e *custom) Unwrap() error { return e.cause }

type panicking struct{}

func (panicking) Error() string { panic(canary) }

func TestTextSurvivesNilsAndPanics(t *testing.T) {
	assert.Equal(t, "<nil>", logsafe.Text(nil))
	assert.Equal(t, "<nil>", logsafe.Text((*pgconn.PgError)(nil)))
	assert.Equal(t, "stopped", logsafe.Text(&custom{msg: "stopped", cause: (*pgconn.PgError)(nil)}))
	assert.Equal(t, "logsafe_test.panicking: its Error method panicked", logsafe.Text(panicking{}))
}

func TestErrorHasTheTextAndTheCause(t *testing.T) {
	refused := refusal()
	err := logsafe.Error(fmt.Errorf("send: %w", refused))
	assert.EqualError(t, err, "send: smtp: reply 550")
	assert.ErrorIs(t, err, refused)
	assert.Equal(t, "signup: send: smtp: reply 550", logsafe.Text(fmt.Errorf("signup: %w", err)))
	assert.NoError(t, logsafe.Error(nil))
}
