package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2/connecthttp"
)

// Route is a plain HTTP route beside the calls, an upload or a download,
// held to the same access rules and answering errors the same way.
type Route struct {
	// Pattern is net/http.ServeMux's, with its method: "POST /files" or
	// "GET /files/{id}". It is what the log names, never the path.
	Pattern string
	// Rule is who may use it.
	Rule *Rule
	// Linked is a GET that the app's pages link to or show, by <a href> or
	// <img src>. A browser sends those with no Origin and no CSRF token, so a
	// session cookie is enough, unless the browser says another site asked
	// (authn.BrowserGuard's CheckLinked). It must change nothing that a user
	// would mind being triggered.
	Linked bool
	// Serve answers the request once its caller is admitted. It returns an
	// error instead of writing one. An error after it has begun to answer
	// cuts the connection, so that what was sent isn't taken for the whole.
	//
	// How large a request may be is Serve's to bound, with
	// http.MaxBytesReader, and how long it may take is Transfer's.
	Serve func(w http.ResponseWriter, r *http.Request) error
	// Transfer is how long the request may take to arrive and be answered,
	// from when its caller is admitted, in place of the http.Server's times,
	// which are too short for a large file. Zero leaves the server's. It
	// doesn't end the request's context.
	Transfer time.Duration
}

// Route adds plain routes, which Mount serves beside the methods.
func (s *Server) Route(routes ...*Route) { s.routes = append(s.routes, routes...) }

func (r *Route) check() error {
	method, path, _ := strings.Cut(r.Pattern, " ")
	switch {
	case method == "" || !strings.Contains(path, "/"):
		return fmt.Errorf("rpc: the route %q needs a pattern with its method, as in \"GET /files/{id}\"", r.Pattern)
	case r.Rule == nil:
		return fmt.Errorf("rpc: the route %q doesn't say who may use it", r.Pattern)
	case r.Serve == nil:
		return fmt.Errorf("rpc: the route %q has nothing to serve it", r.Pattern)
	case r.Linked && method != http.MethodGet:
		return fmt.Errorf("rpc: the route %q can't be Linked: only a GET can", r.Pattern)
	case r.Transfer < 0:
		return fmt.Errorf("rpc: the route %q can't have a negative Transfer", r.Pattern)
	}
	return nil
}

func isRead(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

var routeErrors = connecthttp.NewErrorWriter()

type routeHandler struct {
	s     *Server
	route *Route
}

func (h *routeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := h.s.clock.Now()
	call := newRouteCall(r, h.route, h.s.clock)
	ctx := context.WithValue(r.Context(), callKey{}, call)
	if isRead(r) {
		// As for a call by GET. Serve may say otherwise.
		w.Header().Set("Cache-Control", "no-store")
	}
	out := &routeWriter{ResponseWriter: w}
	told := h.s.answer(ctx, call, start, h.serve(ctx, call, out, r))
	if told == nil {
		return
	}
	if out.begun {
		panic(http.ErrAbortHandler)
	}
	// What Serve said of the answer it didn't give.
	for _, name := range []string{"Accept-Ranges", "Content-Disposition", "Content-Encoding", "Content-Length", "Content-Range", "Etag", "Last-Modified"} {
		w.Header().Del(name)
	}
	w.Header().Set("Cache-Control", "no-store")
	// Without the request's headers: a Content-Type its caller chose could
	// ask for a streaming protocol's error, which goes out as a 200.
	_ = routeErrors.Write(out, (&http.Request{}).WithContext(ctx), told)
}

func (h *routeHandler) serve(ctx context.Context, call *Call, w http.ResponseWriter, r *http.Request) (err error) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if p == http.ErrAbortHandler {
			panic(p)
		}
		err = h.s.panicked(ctx, call, p)
	}()
	admitted, err := h.s.admitBy(ctx, h.route.Rule, call)
	if err != nil {
		return h.s.ended(ctx, err)
	}
	r = r.WithContext(admitted)
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &routeBody{ReadCloser: r.Body, ctx: admitted}
	}
	defer func() {
		// net/http removes an upload's temporary files only from the request
		// it made itself, which this one is a copy of.
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	// Not before: a caller who is refused is held to the server's times.
	h.allowTransfer(w, r)
	err = h.route.Serve(w, r)
	if large := (*http.MaxBytesError)(nil); errors.As(err, &large) && !h.s.cfg.Errors.known(err) {
		return Refuse(ErrTooLarge, "the request is larger than the limit of %d bytes", large.Limit)
	}
	return h.s.ended(admitted, err)
}

// allowTransfer gives the request its route's own time. One without a body has
// no read deadline to move: net/http is by then reading ahead to notice its
// caller leaving, and a deadline would end the request's context when it
// passes.
func (h *routeHandler) allowTransfer(w http.ResponseWriter, r *http.Request) {
	if h.route.Transfer == 0 {
		return
	}
	rc, ends := http.NewResponseController(w), deadline(h.route.Transfer)
	err := rc.SetWriteDeadline(ends)
	if r.Body != nil && r.Body != http.NoBody {
		err = errors.Join(err, rc.SetReadDeadline(ends))
	}
	if err != nil {
		h.s.noTransfer.Do(func() {
			h.s.log.ErrorContext(r.Context(), "rpc: routes are held to the http.Server's times, not their Transfer: a middleware's http.ResponseWriter needs an Unwrap method", "procedure", h.route.Pattern, "err", err)
		})
	}
}

// routeBody says why a request couldn't be read, which would otherwise pass
// for the server failing.
type routeBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b *routeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	large := (*http.MaxBytesError)(nil)
	switch {
	case err == nil, errors.Is(err, io.EOF), errors.Is(err, http.ErrBodyReadAfterClose), errors.As(err, &large):
		return n, err //nolint:wrapcheck // a reader's error is its caller's to compare
	case errors.Is(err, os.ErrDeadlineExceeded), errors.Is(b.ctx.Err(), context.DeadlineExceeded):
		return n, fmt.Errorf("%w: %w", Refuse(ErrTimeout, "the request took too long to arrive"), err)
	case b.ctx.Err() != nil:
		return n, fmt.Errorf("%w: %w", ErrCanceled, err)
	}
	return n, fmt.Errorf("%w: %w", ErrUnreadable, err)
}

// routeWriter knows whether the answer has begun.
type routeWriter struct {
	http.ResponseWriter
	begun bool
}

func (w *routeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *routeWriter) WriteHeader(status int) {
	// The other 1xx come before an answer.
	w.begun = w.begun || status >= http.StatusOK || status == http.StatusSwitchingProtocols
	w.ResponseWriter.WriteHeader(status)
}

func (w *routeWriter) Write(p []byte) (int, error) {
	w.begun = true
	return w.ResponseWriter.Write(p)
}

// ReadFrom keeps net/http's own, which has the kernel send a file.
func (w *routeWriter) ReadFrom(src io.Reader) (int64, error) {
	w.begun = true
	return io.Copy(w.ResponseWriter, src)
}

// FlushError is http.ResponseController's Flush.
func (w *routeWriter) FlushError() error {
	w.begun = true
	return http.NewResponseController(w.ResponseWriter).Flush()
}
