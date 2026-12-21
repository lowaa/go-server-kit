// Package deidentifying is the llmclient.Completer that strips personal
// identifiers from every request before another Completer sends it, and
// puts them back in the answer, through package deidentify. It is on
// unless the caller opts out by name (WithoutDeidentification).
//
// What is stripped: Request.User, the values of Request.SystemData (the
// user's data in the system prompt), and the string members of every
// "enum" and "const" in Request.Schema, since those repeat data (a
// tenant's category names, say) the model must answer with. The rest of
// System is instructions and is sent as written: data in it that isn't in
// SystemData is not stripped.
//
// A User or SystemData value that is a JSON object or array is stripped
// value by value (deidentify.Session.StripJSON), so its structure survives.
package deidentifying

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/lowaa/go-server-kit/deidentify"
	"github.com/lowaa/go-server-kit/llmclient"
)

// ErrImagesNotDeidentified is a request carrying images refused by a
// de-identifying Completer or Chatter: an image can't be stripped of the
// identifiers in it (a name on a receipt, a face), so sending it would make
// Info's Deidentified untrue. Nothing was sent. Send images only through a
// completer that isn't wrapped, under the caller's own decision that the
// provider may see them.
var ErrImagesNotDeidentified = errors.New("deidentifying: request not sent: images can't be de-identified")

// Completer de-identifies every request to the Completer it wraps. It is
// safe for concurrent use: each Complete call has a session of its own.
type Completer struct {
	inner    llmclient.Completer
	redactor *deidentify.Redactor
	logger   *slog.Logger
}

var _ llmclient.Completer = (*Completer)(nil)

type options struct {
	off        bool
	detectors  []deidentify.Detector
	logHandler slog.Handler
}

// Option configures New.
type Option func(*options)

// WithoutDeidentification turns de-identification off: requests go to the
// model with every identifier in them. For local debugging only. New logs
// a warning, and Info reports it, so every result made this way says so.
func WithoutDeidentification() Option {
	return func(o *options) { o.off = true }
}

// WithDetectors replaces the detectors that run alongside each request's
// known values; deidentify.RuleDetectors() unless given.
func WithDetectors(detectors ...deidentify.Detector) Option {
	return func(o *options) { o.detectors = detectors }
}

// WithLogHandler is where the per-request entity counts (never the values)
// and the opt-out warning go; discarded unless given.
func WithLogHandler(h slog.Handler) Option {
	return func(o *options) { o.logHandler = h }
}

// New wraps inner so that every request is de-identified, unless opts hold
// WithoutDeidentification.
func New(inner llmclient.Completer, opts ...Option) (*Completer, error) {
	if inner == nil {
		return nil, errors.New("deidentifying: nil inner completer")
	}
	redactor, logger, err := setup(inner.Info(), opts)
	if err != nil {
		return nil, err
	}
	return &Completer{inner: inner, redactor: redactor, logger: logger}, nil
}

// setup is what New and NewChat share: the logger, and the redactor, nil
// when de-identification is off (which it warns of).
func setup(info llmclient.Info, opts []Option) (*deidentify.Redactor, *slog.Logger, error) {
	o := &options{detectors: deidentify.RuleDetectors(), logHandler: slog.DiscardHandler}
	for _, opt := range opts {
		opt(o)
	}
	logger := slog.New(o.logHandler)
	if o.off {
		logger.Warn("LLM requests are not de-identified: personal identifiers in them reach the model",
			"provider", info.Provider, "model", info.Model)
		return nil, logger, nil
	}
	r, err := deidentify.New(&deidentify.Options{Detectors: o.detectors})
	if err != nil {
		return nil, nil, fmt.Errorf("deidentifying: %w", err)
	}
	return r, logger, nil
}

// Info is the inner Completer's, with whether requests are de-identified
// and by which rules.
func (c *Completer) Info() llmclient.Info {
	return deidentifiedInfo(c.inner.Info(), c.redactor)
}

func deidentifiedInfo(info llmclient.Info, r *deidentify.Redactor) llmclient.Info {
	info.Deidentified = r != nil
	info.Redactor = ""
	if r != nil {
		info.Redactor = r.Version()
	}
	return info
}

type knownValuesKey struct{}

// WithKnownValues adds identifiers the caller already knows may be in the
// requests made under ctx (the user's name and email, say) to what is
// stripped from them. They ride on the context rather than the Request so
// that code building requests needs to know nothing about users, and so
// they can never be sent as part of one.
func WithKnownValues(ctx context.Context, known ...deidentify.KnownValue) context.Context {
	all := slices.Concat(knownValues(ctx), known)
	return context.WithValue(ctx, knownValuesKey{}, all)
}

func knownValues(ctx context.Context) []deidentify.KnownValue {
	known, _ := ctx.Value(knownValuesKey{}).([]deidentify.KnownValue)
	return known
}

// Complete strips req, sends it through the inner Completer and restores
// the identifiers in the answer. If stripping fails -- a detector errors,
// say -- nothing is sent. If some values of the answer hold tokens that
// can't be restored, the error is a *llmclient.UnrestoredError carrying
// the rest of the answer. A request with images is refused with
// ErrImagesNotDeidentified.
func (c *Completer) Complete(ctx context.Context, req *llmclient.Request) (json.RawMessage, error) {
	if c.redactor == nil {
		return c.inner.Complete(ctx, req)
	}
	if len(req.Images) > 0 {
		return nil, ErrImagesNotDeidentified
	}
	s, err := c.redactor.NewSession(knownValues(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("deidentifying: %w", err)
	}
	stripped, err := strip(ctx, s, req)
	if err != nil {
		return nil, fmt.Errorf("deidentifying: request not sent: %w", err)
	}
	info := c.inner.Info()
	// The session logs as its counts per entity type, never its values.
	c.logger.InfoContext(ctx, "LLM request de-identified",
		"provider", info.Provider, "model", info.Model, "entities", s)

	answer, err := c.inner.Complete(ctx, stripped)
	if err != nil {
		return nil, err
	}
	restored, err := s.Rehydrate(answer)
	var rerr *deidentify.RehydrateError
	if errors.As(err, &rerr) {
		return nil, &llmclient.UnrestoredError{Answer: restored, Pointers: rerr.Pointers()}
	}
	if err != nil {
		return nil, fmt.Errorf("deidentifying: restore answer: %w", err)
	}
	return restored, nil
}

// strip is req with every part that may hold the user's data stripped
// through s: the SystemData values in key order, the user message, and the
// schema's enum and const strings, so a request's tokens are numbered the
// same way every time it is made.
func strip(ctx context.Context, s *deidentify.Session, req *llmclient.Request) (*llmclient.Request, error) {
	keys := sortedKeys(req.SystemData)
	texts := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		texts = append(texts, req.SystemData[k])
	}
	texts = append(texts, req.User)

	strippedTexts, schemas, err := stripBatch(ctx, s, texts, []json.RawMessage{req.Schema})
	if err != nil {
		return nil, err
	}
	result := *req
	if req.SystemData != nil {
		result.SystemData = make(map[string]string, len(keys))
		for i, k := range keys {
			result.SystemData[k] = strippedTexts[i]
		}
	}
	result.User = strippedTexts[len(keys)]
	result.Schema = schemas[0]
	return &result, nil
}

// stripBatch strips texts and the enum and const strings of schemas
// through s, and returns them in the order given.
//
// They are stripped together, packed into one JSON value for one
// StripJSON, rather than one at a time: a detector that is a model
// (deidentify.BatchDetector) is then asked once per request, not once per
// part -- a tenant's category names, say, are each in the prompt and in
// the schema's enum.
func stripBatch(ctx context.Context, s *deidentify.Session, texts []string, schemaRaws []json.RawMessage) ([]string, []json.RawMessage, error) {
	schemas := make([]*schemaSlots, len(schemaRaws))
	var schemaStrings []string
	for i, raw := range schemaRaws {
		var err error
		if schemas[i], err = readSchema(raw); err != nil {
			return nil, nil, fmt.Errorf("schema: %w", err)
		}
		schemaStrings = append(schemaStrings, schemas[i].strings()...)
	}

	in := packed{Parts: make([]json.RawMessage, len(texts)), Schema: schemaStrings}
	if in.Schema == nil {
		in.Schema = []string{}
	}
	isJSON := make([]bool, len(texts))
	for i, text := range texts {
		in.Parts[i], isJSON[i] = asPart(text)
	}
	raw, err := json.Marshal(&in)
	if err != nil {
		return nil, nil, err
	}
	stripped, err := s.StripJSON(ctx, raw)
	if err != nil {
		return nil, nil, err
	}
	var out packed
	if err := json.Unmarshal(stripped, &out); err != nil || len(out.Parts) != len(texts) || len(out.Schema) != len(in.Schema) { //nomutant:invert-logical StripJSON keeps the shape, so none of these happens
		return nil, nil, errors.New("stripped request does not unpack")
	}

	strippedTexts := make([]string, len(texts))
	for i, part := range out.Parts {
		if isJSON[i] {
			strippedTexts[i] = string(part)
		} else if err := json.Unmarshal(part, &strippedTexts[i]); err != nil {
			return nil, nil, errors.New("stripped request does not unpack")
		}
	}
	strippedSchemas := make([]json.RawMessage, len(schemas))
	rest := out.Schema
	for i, sc := range schemas {
		n := len(sc.slots)
		if strippedSchemas[i], err = sc.with(rest[:n]); err != nil {
			return nil, nil, fmt.Errorf("schema: %w", err)
		}
		rest = rest[n:]
	}
	return strippedTexts, strippedSchemas, nil
}

// packed is every part of a request that is stripped, as one JSON value.
type packed struct {
	Parts  []json.RawMessage `json:"parts"`
	Schema []string          `json:"schema"`
}

// asPart is text as a JSON value to strip: itself if it is a JSON object or
// array, so its structure survives stripping, else a JSON string. Text that
// only looks like JSON is a string, so a mistaken guess still strips it.
func asPart(text string) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(text)
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed), true
	}
	raw, err := json.Marshal(text)
	if err != nil {
		// A string always marshals.
		panic(err)
	}
	return raw, false
}

// schemaSlots is a request's schema, decoded, with the string members of
// every "enum" and "const" in it: values the answer may hold, and when they
// are the user's data (a category name) the model must see them as the
// prompt shows them, so they are stripped with it.
type schemaSlots struct {
	raw   json.RawMessage
	root  any
	slots []schemaSlot
	// enums are the objects whose enum has a string member.
	enums []map[string]any
}

// schemaSlot is one string of the schema: node[key] if index < 0 (a
// const), else node[key][index] (an enum's member).
type schemaSlot struct {
	node  map[string]any
	key   string
	index int
}

func (sl *schemaSlot) get() string {
	if sl.index < 0 {
		return sl.node[sl.key].(string)
	}
	return sl.node[sl.key].([]any)[sl.index].(string)
}

func (sl *schemaSlot) set(v string) {
	if sl.index < 0 {
		sl.node[sl.key] = v
		return
	}
	sl.node[sl.key].([]any)[sl.index] = v
}

func readSchema(schema json.RawMessage) (*schemaSlots, error) {
	out := &schemaSlots{raw: schema}
	if len(schema) == 0 {
		return out, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(schema)))
	dec.UseNumber()
	if err := dec.Decode(&out.root); err != nil {
		return nil, fmt.Errorf("not JSON: %w", err)
	}
	// Re-encoding would silently drop anything after the first value.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("not one JSON value")
	}
	out.collect(out.root)
	return out, nil
}

// collect finds the slots under v, objects' members in key order.
func (sc *schemaSlots) collect(v any) {
	switch node := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(node)) {
			if !sc.collectSlots(node, k) {
				sc.collect(node[k])
			}
		}
	case []any:
		for _, child := range node {
			sc.collect(child)
		}
	}
}

// collectSlots adds node[k] if it is an enum's members or a const string,
// and reports whether it was: a slot is a value, not more schema to search.
func (sc *schemaSlots) collectSlots(node map[string]any, k string) bool {
	switch c := node[k].(type) {
	case []any:
		if k != "enum" {
			return false
		}
		if slices.ContainsFunc(c, func(m any) bool { _, ok := m.(string); return ok }) {
			sc.enums = append(sc.enums, node)
		}
		for i, m := range c {
			if _, ok := m.(string); ok {
				sc.slots = append(sc.slots, schemaSlot{node: node, key: k, index: i})
			}
		}
		return true
	case string:
		if k != "const" {
			return false
		}
		sc.slots = append(sc.slots, schemaSlot{node: node, key: k, index: -1})
		return true
	}
	return false
}

func (sc *schemaSlots) strings() []string {
	out := make([]string, len(sc.slots))
	for i := range sc.slots {
		out[i] = sc.slots[i].get()
	}
	return out
}

// with is the schema with its strings replaced by stripped, in slot order;
// byte for byte the schema as given if none changed. Two members of an enum
// that strip to the same text are kept once, as an enum must not repeat
// itself. They can only be spellings of one value ("Alice", "ALICE"),
// which share a token everywhere the session strips them, prompt included,
// and the token is restored as the first spelling seen.
func (sc *schemaSlots) with(stripped []string) (json.RawMessage, error) {
	changed := false
	for i := range sc.slots {
		if sc.slots[i].get() != stripped[i] {
			changed = true
			sc.slots[i].set(stripped[i])
		}
	}
	for _, node := range sc.enums {
		members := node["enum"].([]any)
		kept := make([]any, 0, len(members))
		seen := map[string]bool{}
		for _, m := range members {
			if str, ok := m.(string); ok {
				if seen[str] {
					changed = true
					continue
				}
				seen[str] = true
			}
			kept = append(kept, m)
		}
		node["enum"] = kept
	}
	if !changed {
		return sc.raw, nil
	}
	return json.Marshal(sc.root)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
