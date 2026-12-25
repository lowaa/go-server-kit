package rpc_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/lowaa/go-server-kit/auth/authn"
	"github.com/lowaa/go-server-kit/web/rpc"
	rpcv1 "github.com/lowaa/go-server-kit/web/rpc/gen/serverkit/rpc/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
)

type serveFunc = func(w http.ResponseWriter, r *http.Request) error

// told is an error answer, as a page reads it.
type told struct {
	Status  int
	Connect string `json:"code"`
	Message string `json:"message"`
	Details []struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"details"`
	detail *rpcv1.ErrorDetail
}

func toldBy(t testing.TB, status int, header http.Header, body io.Reader) *told {
	t.Helper()
	assert.Equal(t, "application/json", header.Get("Content-Type"))
	out := &told{Status: status, detail: &rpcv1.ErrorDetail{}}
	require.NoError(t, json.NewDecoder(body).Decode(out))
	require.Len(t, out.Details, 1)
	assert.Equal(t, "serverkit.rpc.v1.ErrorDetail", out.Details[0].Type)
	raw, err := base64.RawStdEncoding.DecodeString(out.Details[0].Value)
	require.NoError(t, err)
	require.NoError(t, proto.Unmarshal(raw, out.detail))
	return out
}

func bearerOf(app *notesapp.App) http.Header {
	return http.Header{"Authorization": {"Bearer " + app.User.Valid}}
}

func send(app *notesapp.App, method, path string, header http.Header, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	for name, values := range header {
		r.Header[name] = values
	}
	rec := httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, r)
	return rec
}

func logTo(log *logs) func(*rpc.Config) {
	return func(cfg *rpc.Config) { cfg.Logger = log.handler() }
}

func TestRoute_ServesWhoItsRuleAdmits(t *testing.T) {
	log := &logs{}
	var call *rpc.Call
	var user *authn.User
	serve := func(w http.ResponseWriter, r *http.Request) error {
		call = rpc.CallFrom(r.Context())
		user, _ = authn.UserFromContext(r.Context())
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		w.WriteHeader(http.StatusCreated)
		_, err = fmt.Fprintf(w, "%s is %s", r.PathValue("id"), body)
		return err
	}
	app := notesapp.New(t, &notesapp.Service{}, logTo(log),
		&rpc.Route{Pattern: "POST /files/{id}", Rule: rpc.Authenticated(), Serve: serve},
		&rpc.Route{Pattern: "POST /admin", Rule: rpc.Allow(func(context.Context) error { return rpc.ErrForbidden }), Serve: serve},
		&rpc.Route{Pattern: "POST /public", Rule: rpc.Public(), Serve: serve})

	rec := send(app, http.MethodPost, "/files/a-secret-name", bearerOf(app), strings.NewReader("hello"))
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "a-secret-name is hello", rec.Body.String())
	assert.Empty(t, rec.Header().Get("Cache-Control"), "a write's answer isn't cached anyway")
	require.NotNil(t, user)
	assert.Equal(t, "POST /files/{id}", call.Procedure)
	assert.Equal(t, http.MethodPost, call.HTTPMethod())
	assert.Nil(t, call.Method)
	assert.Contains(t, log.String(), `msg="call served" procedure="POST /files/{id}" request_id=`+call.ID)
	assert.NotContains(t, log.String(), "a-secret-name")

	call = nil
	for path, tc := range map[string]struct {
		header http.Header
		code   string
		status int
	}{
		"/files/1": {nil, "unauthenticated", http.StatusUnauthorized},
		"/admin":   {bearerOf(app), "forbidden", http.StatusForbidden},
		"/public":  {bearerOf(app), "cross_origin", http.StatusForbidden},
	} {
		rec := send(app, http.MethodPost, path, tc.header, unread{t})
		got := toldBy(t, rec.Code, rec.Header(), rec.Body)
		assert.Equal(t, tc.status, got.Status, path)
		assert.Equal(t, tc.code, got.detail.GetCode(), path)
		assert.Nil(t, call, "%s was served", path)
	}

	rec = send(app, http.MethodPost, "/public", http.Header{"Origin": {notesapp.Origin}}, nil)
	assert.Equal(t, http.StatusCreated, rec.Code)
}

// linkedApp has the same download twice, once Linked, and one open to anyone.
func linkedApp(t *testing.T) *notesapp.App {
	serve := func(w http.ResponseWriter, r *http.Request) error {
		if call := rpc.CallFrom(r.Context()); call.Linked() != (r.URL.Path != "/strict") {
			return errors.New("the call doesn't say whether it is linked")
		}
		_, err := io.WriteString(w, "the file")
		return err
	}
	denied := rpc.Allow(func(context.Context) error { return notesapp.ErrNoNote })
	return notesapp.New(t, &notesapp.Service{}, nil,
		&rpc.Route{Pattern: "GET /strict", Rule: rpc.Authenticated(), Serve: serve},
		&rpc.Route{Pattern: "GET /linked", Rule: rpc.Authenticated(), Linked: true, Serve: serve},
		&rpc.Route{Pattern: "GET /denied", Rule: denied, Linked: true, Serve: serve},
		&rpc.Route{Pattern: "GET /open", Rule: rpc.Public(), Linked: true, Serve: serve})
}

func TestRoute_ALinkedReadNeedsTheCookieAndNoOtherSite(t *testing.T) {
	app := linkedApp(t)
	for site, admits := range map[string]bool{"same-origin": true, "none": true, "": true, "same-site": false, "cross-site": false, "elsewhere": false} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for path, header := range map[string]http.Header{
				"/linked": {"Cookie": {notesapp.Cookie + "=" + app.User.Valid}},
				"/open":   {},
			} {
				if site != "" {
					header.Set("Sec-Fetch-Site", site)
				}
				rec := send(app, method, path, header, nil)
				at := fmt.Sprintf("%s %s from %q", method, path, site)
				if admits {
					assert.Equal(t, http.StatusOK, rec.Code, at)
					continue
				}
				assert.Equal(t, http.StatusForbidden, rec.Code, at)
				assert.Equal(t, "cross_origin", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode(), at)
			}
		}
	}
}

// Linked lets off the origin and the token, and nothing else.
func TestRoute_ALinkedReadIsStillHeldToItsRule(t *testing.T) {
	app := linkedApp(t)
	cookie := func(token string) http.Header {
		return http.Header{"Cookie": {notesapp.Cookie + "=" + token}, "Sec-Fetch-Site": {"same-origin"}}
	}
	for name, tc := range map[string]struct {
		path   string
		header http.Header
		code   string
	}{
		"nobody":                    {"/linked", nil, "unauthenticated"},
		"a bad cookie":              {"/linked", cookie("bad"), "unauthenticated"},
		"the app's rule":            {"/denied", cookie(app.User.Valid), "no_note"},
		"a route that isn't linked": {"/strict", cookie(app.User.Valid), "cross_origin"},
	} {
		rec := send(app, http.MethodGet, tc.path, tc.header, nil)
		assert.Equal(t, tc.code, toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode(), name)
	}
	for _, refused := range app.User.Refused {
		rec := send(app, http.MethodGet, "/linked", cookie(refused.Token), nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, refused.Guarantee)
	}

	header := cookie(app.User.Valid)
	header.Set("Origin", notesapp.Origin)
	rec := send(app, http.MethodGet, "/strict", header, nil)
	assert.Equal(t, "csrf", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode())
	header.Set(authn.CSRFHeader, app.User.CSRFToken)
	assert.Equal(t, http.StatusOK, send(app, http.MethodGet, "/strict", header, nil).Code)
}

// anyMethod is a mux that takes no notice of a pattern's method.
type anyMethod struct{ mux *http.ServeMux }

func (m anyMethod) Handle(pattern string, h http.Handler) {
	_, path, ok := strings.Cut(pattern, " ")
	if !ok {
		path = pattern
	}
	m.mux.Handle(path, h)
}

func TestRoute_OnlyAReadIsLetOffWhateverTheMuxDoes(t *testing.T) {
	app := linkedApp(t)
	mux := http.NewServeMux()
	require.NoError(t, app.Server.Mount(anyMethod{mux}))
	app.Handler = mux
	header := http.Header{"Cookie": {notesapp.Cookie + "=" + app.User.Valid}, "Sec-Fetch-Site": {"same-origin"}}
	assert.Equal(t, http.StatusOK, send(app, http.MethodGet, "/linked", header, nil).Code)
	assert.Equal(t, http.StatusForbidden, send(app, http.MethodPost, "/linked", header, nil).Code)
}

func TestRoute_AnswersErrorsAsACallDoes(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		text   string
		level  string
	}{
		"registered":   {fmt.Errorf("select from files: %w", notesapp.ErrNoNote), http.StatusNotFound, "no_note", "there is no such note", "INFO"},
		"invalid":      {rpc.Invalid(&rpc.FieldError{Field: "file", Rule: "type", Message: "must be a photo"}), http.StatusBadRequest, "invalid", "the request is invalid: file: must be a photo", "INFO"},
		"unregistered": {errors.New("dsn=postgres://secret"), http.StatusInternalServerError, "internal", "internal error (request ", "ERROR"},
		"too large":    {fmt.Errorf("copy: %w", &http.MaxBytesError{Limit: 7}), http.StatusTooManyRequests, "too_large", "the request is larger than the limit of 7 bytes", "INFO"},
		"registered, and too large": {fmt.Errorf("%w: %w", notesapp.ErrArchived, &http.MaxBytesError{Limit: 7}), http.StatusBadRequest, "archived",
			"the note is archived: http: request body too large", "INFO"},
	} {
		t.Run(name, func(t *testing.T) {
			log := &logs{}
			app := notesapp.New(t, &notesapp.Service{}, logTo(log), &rpc.Route{Pattern: "GET /f", Rule: rpc.Authenticated(), Serve: func(w http.ResponseWriter, _ *http.Request) error {
				w.Header().Set("Content-Length", "1000")
				w.Header().Set("Content-Disposition", "attachment")
				w.Header().Set("Cache-Control", "max-age=60")
				w.Header().Set("Content-Type", "image/png")
				w.WriteHeader(http.StatusEarlyHints)
				return tc.err
			}})
			header := bearerOf(app)
			// A caller's Content-Type can't turn an error into a 200.
			header.Set("Content-Type", "application/grpc")
			srv := app.Listen(t, false)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/f", nil)
			require.NoError(t, err)
			req.Header = header
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = res.Body.Close() }()

			got := toldBy(t, res.StatusCode, res.Header, res.Body)

			assert.Equal(t, tc.status, got.Status)
			assert.Equal(t, tc.code, got.detail.GetCode())
			assert.True(t, strings.HasPrefix(got.Message, tc.text), got.Message)
			assert.NotContains(t, got.Message, "secret")
			assert.Equal(t, "no-store", res.Header.Get("Cache-Control"))
			assert.Empty(t, res.Header.Get("Content-Disposition"))
			assert.Contains(t, log.String(), "level="+tc.level)
			assert.Contains(t, log.String(), "request_id="+got.detail.GetRequestId())
		})
	}
}

func TestRoute_AStreamingContentTypeStillGetsAnErrorStatus(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil, &rpc.Route{Pattern: "POST /f", Rule: rpc.Authenticated(), Serve: func(http.ResponseWriter, *http.Request) error { return nil }})
	for _, contentType := range []string{"application/grpc", "application/grpc-web", "application/connect+proto"} {
		rec := send(app, http.MethodPost, "/f", http.Header{"Content-Type": {contentType}}, nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, contentType)
	}
}

func TestRoute_APanicIsInternal(t *testing.T) {
	log := &logs{}
	app := notesapp.New(t, &notesapp.Service{}, logTo(log), &rpc.Route{Pattern: "GET /f/{id}", Rule: rpc.Authenticated(), Serve: func(_ http.ResponseWriter, r *http.Request) error {
		if r.PathValue("id") == "abort" {
			panic(http.ErrAbortHandler)
		}
		panic("can't take " + r.PathValue("id"))
	}})
	rec := send(app, http.MethodGet, "/f/a-secret", bearerOf(app), nil)
	assert.Equal(t, "internal", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode())
	assert.Contains(t, log.String(), "route_test.go")
	assert.NotContains(t, log.String(), "a-secret")

	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { send(app, http.MethodGet, "/f/abort", bearerOf(app), nil) })
}

// Half a file must never look like a whole one.
func TestRoute_AnErrorOnceTheAnswerHasBegunCutsIt(t *testing.T) {
	broken := errors.New("the disk went")
	for name, begin := range map[string]serveFunc{
		"written": func(w http.ResponseWriter, _ *http.Request) error { _, _ = io.WriteString(w, "half"); return broken },
		"copied": func(w http.ResponseWriter, _ *http.Request) error {
			_, _ = io.Copy(w, strings.NewReader("half"))
			return broken
		},
		"flushed": func(w http.ResponseWriter, _ *http.Request) error {
			return errors.Join(http.NewResponseController(w).Flush(), broken)
		},
		"a status": func(w http.ResponseWriter, _ *http.Request) error { w.WriteHeader(http.StatusOK); return broken },
	} {
		overBothVersions(t, func(t *testing.T, http2 bool) {
			log := &logs{}
			app := notesapp.New(t, &notesapp.Service{}, logTo(log), &rpc.Route{Pattern: "GET /f", Rule: rpc.Authenticated(), Serve: begin})
			srv := app.Listen(t, http2)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/f", nil)
			require.NoError(t, err)
			req.Header = bearerOf(app)
			res, err := srv.Client().Do(req)
			if err == nil {
				_, err = io.ReadAll(res.Body)
				_ = res.Body.Close()
			}
			require.Error(t, err, name)
			assert.Contains(t, log.String(), "the disk went", name)
		})
	}
}

// onlyWriter is an http.ResponseWriter that has the kernel's way of sending
// a file, and says whether it was used.
type onlyWriter struct {
	*httptest.ResponseRecorder
	used bool
}

func (w *onlyWriter) ReadFrom(src io.Reader) (int64, error) {
	w.used = true
	return io.Copy(w.ResponseRecorder, src)
}

func TestRoute_KeepsTheServersOwnWayToSendAFile(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, nil, &rpc.Route{Pattern: "GET /f", Rule: rpc.Authenticated(), Serve: func(w http.ResponseWriter, r *http.Request) error {
		http.ServeContent(w, r, "f.txt", time.Time{}, strings.NewReader("hello"))
		return nil
	}})
	r := httptest.NewRequest(http.MethodGet, "/f", nil)
	r.Header = bearerOf(app)
	w := &onlyWriter{ResponseRecorder: httptest.NewRecorder()}
	app.Handler.ServeHTTP(w, r)
	assert.Equal(t, "hello", w.Body.String())
	assert.True(t, w.used)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
}

func TestRoute_SaysWhyARequestCouldNotBeRead(t *testing.T) {
	readAll := func(limit int64, within time.Duration) serveFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if within > 0 {
				if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(within)); err != nil {
					return err
				}
			}
			_, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, limit))
			if err != nil {
				return fmt.Errorf("store: %w", err)
			}
			return nil
		}
	}
	never, w := io.Pipe()
	defer func() { _ = w.Close() }()
	for name, tc := range map[string]struct {
		serve serveFunc
		body  io.Reader
		code  string
	}{
		"too large": {readAll(3, 0), strings.NewReader("four"), "too_large"},
		"too slow":  {readAll(3, short), never, "timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			app := notesapp.New(t, &notesapp.Service{}, nil, &rpc.Route{Pattern: "POST /f", Rule: rpc.Authenticated(), Serve: tc.serve})
			srv := app.Listen(t, false)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/f", tc.body)
			require.NoError(t, err)
			req.Header = bearerOf(app)
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = res.Body.Close() }()
			assert.Equal(t, tc.code, toldBy(t, res.StatusCode, res.Header, res.Body).detail.GetCode())
		})
	}
}

type brokenBody struct{ err error }

func (b brokenBody) Read([]byte) (int, error) { return 0, b.err }

func TestRoute_ABodyThatBreaksOffIsNotTheServersFault(t *testing.T) {
	var read error
	app := notesapp.New(t, &notesapp.Service{}, nil, &rpc.Route{Pattern: "POST /f", Rule: rpc.Authenticated(), Serve: func(_ http.ResponseWriter, r *http.Request) error {
		_, read = io.ReadAll(r.Body)
		return read
	}})
	rec := send(app, http.MethodPost, "/f", bearerOf(app), brokenBody{io.ErrUnexpectedEOF})
	assert.Equal(t, "unreadable", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode())
	require.ErrorIs(t, read, io.ErrUnexpectedEOF)

	// Reading after the end of the request is the handler's own bug.
	rec = send(app, http.MethodPost, "/f", bearerOf(app), brokenBody{http.ErrBodyReadAfterClose})
	assert.Equal(t, "internal", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode())

	ctx, leave := context.WithCancel(t.Context())
	leave()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/f", brokenBody{io.ErrUnexpectedEOF})
	r.Header = bearerOf(app)
	rec = httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, r)
	assert.Equal(t, "canceled", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode())
	require.ErrorIs(t, read, rpc.ErrCanceled)
}

// hurried gives each caller no time at all.
type hurried struct{ rpc.Authenticator }

func (h hurried) Authenticate(ctx context.Context, call *rpc.Call) (context.Context, error) {
	ctx, err := h.Authenticator.Authenticate(ctx, call)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
	context.AfterFunc(ctx, cancel)
	return ctx, nil
}

func TestRoute_ADeadlineItsAuthenticatorSetIsATimeout(t *testing.T) {
	app := notesapp.New(t, &notesapp.Service{}, func(cfg *rpc.Config) { cfg.Authenticator = hurried{cfg.Authenticator} },
		&rpc.Route{Pattern: "GET /f", Rule: rpc.Authenticated(), Serve: func(_ http.ResponseWriter, r *http.Request) error {
			<-r.Context().Done()
			return r.Context().Err()
		}},
		&rpc.Route{Pattern: "POST /f", Rule: rpc.Authenticated(), Serve: func(_ http.ResponseWriter, r *http.Request) error {
			_, err := io.ReadAll(r.Body)
			return err
		}})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		rec := send(app, method, "/f", bearerOf(app), brokenBody{io.ErrUnexpectedEOF})
		assert.Equal(t, "timeout", toldBy(t, rec.Code, rec.Header(), rec.Body).detail.GetCode(), method)
	}
}

func TestRoute_RemovesAnUploadsTemporaryFiles(t *testing.T) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "a.txt")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, 1<<10))
	require.NoError(t, err)
	require.NoError(t, form.Close())
	kept := ""
	app := notesapp.New(t, &notesapp.Service{}, nil, &rpc.Route{Pattern: "POST /f", Rule: rpc.Authenticated(), Serve: func(_ http.ResponseWriter, r *http.Request) error {
		// Less memory than the file, so it goes to disk. ParseMultipartForm
		// allows 10 MB beyond what it is given for what isn't a file.
		if err := r.ParseMultipartForm(-10 << 20); err != nil {
			return err
		}
		f, err := r.MultipartForm.File["file"][0].Open()
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if onDisk, ok := f.(*os.File); ok {
			kept = onDisk.Name()
		}
		return nil
	}})
	header := bearerOf(app)
	header.Set("Content-Type", form.FormDataContentType())
	rec := send(app, http.MethodPost, "/f", header, &body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotEmpty(t, kept, "the upload was meant to go to disk")
	assert.NoFileExists(t, kept)
}

func TestMount_RefusesAnIncompleteRoute(t *testing.T) {
	serve := func(http.ResponseWriter, *http.Request) error { return nil }
	for name, tc := range map[string]struct {
		route *rpc.Route
		want  string
	}{
		"no method":       {&rpc.Route{Pattern: "/f", Rule: rpc.Public(), Serve: serve}, "needs a pattern with its method"},
		"no path":         {&rpc.Route{Pattern: "GET", Rule: rpc.Public(), Serve: serve}, "needs a pattern with its method"},
		"nothing":         {&rpc.Route{}, "needs a pattern with its method"},
		"no rule":         {&rpc.Route{Pattern: "GET /f", Serve: serve}, "doesn't say who may use it"},
		"no handler":      {&rpc.Route{Pattern: "GET /f", Rule: rpc.Public()}, "has nothing to serve it"},
		"a linked write":  {&rpc.Route{Pattern: "POST /f", Rule: rpc.Public(), Linked: true, Serve: serve}, "only a GET can"},
		"a negative time": {&rpc.Route{Pattern: "GET /f", Rule: rpc.Public(), Transfer: -1, Serve: serve}, "can't have a negative Transfer"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, err := rpc.NewServer(&rpc.Config{Access: usersOnly(), Authenticator: anyone{}})
			require.NoError(t, err)
			srv.Route(&rpc.Route{Pattern: "GET /good", Rule: rpc.Public(), Serve: serve}, tc.route)
			mux := http.NewServeMux()
			require.ErrorContains(t, srv.Mount(mux), tc.want)
			_, pattern := mux.Handler(&http.Request{Method: http.MethodGet, URL: mustURL(t, "/good")})
			assert.Empty(t, pattern, "nothing is mounted")
		})
	}
}

func TestServer_ErrorsAreTheConfigsOrTheKits(t *testing.T) {
	mine := rpc.NewErrors(rpc.ErrorCode{Err: notesapp.ErrNoNote, Code: "no_note", Connect: connect.CodeNotFound})
	srv, err := rpc.NewServer(&rpc.Config{Access: usersOnly(), Authenticator: anyone{}, Errors: mine})
	require.NoError(t, err)
	assert.Same(t, mine, srv.Errors())
	srv, err = rpc.NewServer(&rpc.Config{Access: usersOnly(), Authenticator: anyone{}})
	require.NoError(t, err)
	assert.NotNil(t, srv.Errors())
}

// serverTime is the http.Server's own limit in the tests of Transfer: long
// enough to admit a caller within, however busy the machine.
const serverTime = 5 * short

// waitPastServerTime is a transfer that outlasts the server's own limit.
func waitPastServerTime() { time.Sleep(2 * serverTime) }

// overTransfers runs f with and without a Transfer, over both versions.
func overTransfers(t *testing.T, f func(t *testing.T, http2 bool, transfer time.Duration)) {
	overBothVersions(t, func(t *testing.T, http2 bool) {
		for name, transfer := range map[string]time.Duration{"the server's time": 0, "its own time": time.Minute} {
			t.Run(name, func(t *testing.T) {
				t.Parallel() // each waits for the clock
				f(t, http2, transfer)
			})
		}
	})
}

func download(t *testing.T, app *notesapp.App, srv *httptest.Server) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/f", nil)
	require.NoError(t, err)
	req.Header = bearerOf(app)
	res, err := srv.Client().Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return string(body), err
}

func TestRoute_TransferIsHowLongADownloadMayTake(t *testing.T) {
	overTransfers(t, func(t *testing.T, http2 bool, transfer time.Duration) {
		app := notesapp.New(t, &notesapp.Service{}, logTo(&logs{}), &rpc.Route{Pattern: "GET /f", Rule: rpc.Authenticated(), Transfer: transfer,
			Serve: func(w http.ResponseWriter, _ *http.Request) error {
				if _, err := io.WriteString(w, "half and "); err != nil {
					return err
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					return err
				}
				waitPastServerTime()
				_, err := io.WriteString(w, "half")
				return err
			}})
		srv := app.ListenWith(t, http2, func(srv *http.Server) { srv.WriteTimeout = serverTime })

		got, err := download(t, app, srv)

		if transfer == 0 {
			require.Error(t, err)
			return
		}
		require.NoError(t, err)
		assert.Equal(t, "half and half", got)
	})
}

func TestRoute_TransferIsHowLongAnUploadMayTake(t *testing.T) {
	overTransfers(t, func(t *testing.T, http2 bool, transfer time.Duration) {
		app := notesapp.New(t, &notesapp.Service{}, logTo(&logs{}), &rpc.Route{Pattern: "POST /f", Rule: rpc.Authenticated(), Transfer: transfer,
			Serve: func(w http.ResponseWriter, r *http.Request) error {
				got, err := io.ReadAll(r.Body)
				if err != nil {
					return err
				}
				_, err = w.Write(got)
				return err
			}})
		srv := app.ListenWith(t, http2, func(srv *http.Server) { srv.ReadTimeout = serverTime })
		body, w := io.Pipe()
		go func() {
			_, _ = io.WriteString(w, "half and ")
			waitPastServerTime()
			_, _ = io.WriteString(w, "half")
			_ = w.Close()
		}()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/f", body)
		require.NoError(t, err)
		req.Header = bearerOf(app)

		res, err := srv.Client().Do(req)

		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		if transfer == 0 {
			assert.Equal(t, "timeout", toldBy(t, res.StatusCode, res.Header, res.Body).detail.GetCode())
			return
		}
		got, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		assert.Equal(t, "half and half", string(got))
	})
}

// deadlineWriter records the deadlines it is given.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	reads, writes []time.Time
}

func (w *deadlineWriter) SetReadDeadline(at time.Time) error {
	w.reads = append(w.reads, at)
	return nil
}

func (w *deadlineWriter) SetWriteDeadline(at time.Time) error {
	w.writes = append(w.writes, at)
	return nil
}

func TestRoute_TransferIsForAnAdmittedCaller(t *testing.T) {
	serve := func(http.ResponseWriter, *http.Request) error { return nil }
	app := notesapp.New(t, &notesapp.Service{}, nil,
		&rpc.Route{Pattern: "GET /own", Rule: rpc.Authenticated(), Transfer: time.Hour, Serve: serve},
		&rpc.Route{Pattern: "POST /own", Rule: rpc.Authenticated(), Transfer: time.Hour, Serve: serve},
		&rpc.Route{Pattern: "POST /servers", Rule: rpc.Authenticated(), Serve: serve})
	serveTo := func(method, path string, body io.Reader, header http.Header) *deadlineWriter {
		r := httptest.NewRequest(method, path, body)
		r.Header = header
		w := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		app.Handler.ServeHTTP(w, r)
		return w
	}

	before := time.Now()
	w := serveTo(http.MethodPost, "/own", strings.NewReader("a file"), bearerOf(app))
	assert.Equal(t, http.StatusOK, w.Code)
	for _, set := range [][]time.Time{w.reads, w.writes} {
		require.Len(t, set, 1)
		assert.False(t, set[0].Before(before.Add(time.Hour)))
		assert.False(t, set[0].After(time.Now().Add(time.Hour)))
	}

	w = serveTo(http.MethodGet, "/own", nil, bearerOf(app))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Len(t, w.writes, 1)
	assert.Empty(t, w.reads, "with no body to read, a read deadline would only end the request's context")

	w = serveTo(http.MethodPost, "/own", strings.NewReader("a file"), http.Header{})
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Empty(t, append(w.reads, w.writes...), "a refused caller gets no more time")

	w = serveTo(http.MethodPost, "/servers", strings.NewReader("a file"), bearerOf(app))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, append(w.reads, w.writes...), "the server's times are left alone")
}

func TestRoute_SaysOnceThatTransferCannotBeKept(t *testing.T) {
	log := &logs{}
	app := notesapp.New(t, &notesapp.Service{}, logTo(log), &rpc.Route{Pattern: "GET /f", Rule: rpc.Authenticated(), Transfer: time.Hour,
		Serve: func(w http.ResponseWriter, _ *http.Request) error { _, err := io.WriteString(w, "served"); return err }})
	for range 2 {
		// A recorder has no deadlines to move.
		assert.Equal(t, "served", send(app, http.MethodGet, "/f", bearerOf(app), nil).Body.String())
	}
	assert.Equal(t, 1, strings.Count(log.String(), "not their Transfer"), log.String())
	assert.Contains(t, log.String(), `procedure="GET /f"`)
}
