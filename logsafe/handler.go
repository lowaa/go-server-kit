package logsafe

import (
	"context"
	"errors"
	"log/slog"
)

// Handler passes records on with every error-valued attribute replaced by an
// error that has only its Text. The record's message and its other
// attributes are left alone.
type Handler struct {
	next slog.Handler
}

// NewHandler wraps next. A handler that needs the errors themselves (one that
// picks a level by errors.Is, say) goes outside it, not in next.
func NewHandler(next slog.Handler) *Handler {
	return &Handler{next: next}
}

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(safeAttr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Handler{next: h.next.WithAttrs(safeAttrs(attrs))}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{next: h.next.WithGroup(name)}
}

func safeAttrs(attrs []slog.Attr) []slog.Attr {
	safe := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		safe[i] = safeAttr(a)
	}
	return safe
}

func safeAttr(a slog.Attr) slog.Attr {
	a.Value = a.Value.Resolve()
	switch a.Value.Kind() {
	case slog.KindGroup:
		a.Value = slog.GroupValue(safeAttrs(a.Value.Group())...)
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			// Still an error, so next can tell it from a string, but one
			// that has nothing to unwrap.
			a.Value = slog.AnyValue(errors.New(text(err)))
		}
	}
	return a
}
