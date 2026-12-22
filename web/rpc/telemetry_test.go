package rpc_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/lowaa/go-server-kit/web/rpc"
	notesv1 "github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1"
	"github.com/lowaa/go-server-kit/web/rpc/internal/gen/notes/v1/notesv1connect"
	"github.com/lowaa/go-server-kit/web/rpc/internal/notesapp"
)

// Every call is traced, measured and logged on both sides, and nothing of
// what was said is in any of it.
func TestTelemetry_HasEachCallAndNeverWhatWasSaid(t *testing.T) {
	const secret = "sensitive"
	log := &logs{}
	spans := tracetest.NewInMemoryExporter()
	tracer := trace.NewTracerProvider(trace.WithSyncer(spans))
	reader := metric.NewManualReader()
	meter := metric.NewMeterProvider(metric.WithReader(reader))
	app := notesapp.New(t, &notesapp.Service{Get: func(_ context.Context, req *notesv1.GetNoteRequest) (*notesv1.GetNoteResponse, error) {
		if req.GetId() == secret+"-missing" {
			return nil, notesapp.ErrNoNote
		}
		return &notesv1.GetNoteResponse{Note: &notesv1.Note{Id: req.GetId(), Title: secret}}, nil
	}}, func(cfg *rpc.Config) {
		cfg.Logger, cfg.TracerProvider, cfg.MeterProvider, cfg.AllowJSON, cfg.RefuseUnknownFields = log.handler(), tracer, meter, true, true
	})
	srv := app.Listen(t, false)
	c, err := rpc.NewClient(&rpc.ClientConfig{HTTP: srv.Client(), URL: srv.URL, TracerProvider: tracer, MeterProvider: meter,
		Token: func(context.Context) (string, error) { return app.User.Valid, nil }})
	require.NoError(t, err)
	client := notesv1connect.NewNoteServiceClient(c)

	_, err = client.GetNote(t.Context(), &notesv1.GetNoteRequest{Id: secret})
	require.NoError(t, err)
	_, err = client.GetNote(t.Context(), &notesv1.GetNoteRequest{Id: secret + "-missing"})
	require.Error(t, err)
	_, err = client.CreateNote(t.Context(), &notesv1.CreateNoteRequest{Note: &notesv1.Note{Title: secret + secret + secret}})
	require.ErrorIs(t, err, rpc.ErrInvalid)
	for _, body := range []string{`{"note":{"title":` + secret + `}}`, `{"note":{"title":"ok","colour":"` + secret + `"}}`} {
		_, _ = postJSON(t, srv.URL, app, body)
	}

	names := map[string]int{}
	for _, s := range spans.GetSpans() {
		names[s.SpanKind.String()+" "+s.Name]++
	}
	assert.Equal(t, map[string]int{
		"client notes.v1.NoteService/GetNote": 2, "server notes.v1.NoteService/GetNote": 2,
		"client notes.v1.NoteService/CreateNote": 1, "server notes.v1.NoteService/CreateNote": 3,
	}, names)
	var measured metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &measured))
	metrics, err := json.Marshal(measured)
	require.NoError(t, err)
	assert.Contains(t, string(metrics), "rpc.server")
	assert.Contains(t, string(metrics), "rpc.client")
	traced, err := json.Marshal(spans.GetSpans())
	require.NoError(t, err)
	for where, text := range map[string]string{"log": log.String(), "metrics": string(metrics), "spans": string(traced)} {
		assert.NotContains(t, text, secret, where)
		assert.NotContains(t, text, app.User.Valid, where)
	}
	assert.Contains(t, log.String(), "call served")
	assert.Contains(t, log.String(), "code=unreadable")
	assert.Contains(t, log.String(), "code=unknown_field")
}
