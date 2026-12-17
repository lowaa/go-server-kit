// Package llmclient is the provider-neutral part of asking an LLM for
// JSON: a system prompt and a user message go in with a JSON Schema, and
// schema-constrained JSON comes back. What the JSON means is the caller's
// business (an invoice's line items, say, or a support ticket's fields), so
// a new provider -- a self-hosted model, say -- is one more Completer
// rather than a change to every caller.
package llmclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Request is one structured completion.
type Request struct {
	// System is the instructions. Callers put anything a user typed in User,
	// never here, so it stays data rather than instructions.
	//
	// Data of the user's that the instructions need (the names of their own
	// categories, say) goes in SystemData, each value at a {{name}} slot in
	// System: then a de-identifying Completer can strip the data without
	// mangling the instructions around it.
	System string
	// SystemData fills System's {{name}} slots, a name being lower case
	// letters, digits and '_'. Nil means System has no slots and is sent as
	// it is; otherwise every slot needs a value and every value a slot.
	//
	// Values are put in as they are, in the system message, so they carry
	// its authority: encode each as data (a JSON list, say), and have the
	// instructions say it is only data, as for User.
	SystemData map[string]string
	User       string
	// Images are shown to the model with User, which says what to do with
	// them. The model must be one that takes images; one that doesn't fails
	// as a ProviderError.
	Images []Image
	// SchemaName names the schema to providers that want one (OpenRouter's
	// json_schema.name); it carries no meaning of its own.
	SchemaName string
	// Schema is the JSON Schema the response must match. It must be written
	// for strict mode: every object lists all of its properties in
	// "required" and sets "additionalProperties": false, since OpenRouter's
	// strict structured outputs reject a schema that doesn't.
	Schema json.RawMessage
}

// Info identifies the provider and model a Completer sends every request
// to, and whether identifiers are stripped from requests first, so a
// caller can record it with each result.
type Info struct {
	Provider string
	Model    string
	// Deidentified is whether personal identifiers are stripped from every
	// request before it is sent (see package deidentifying).
	Deidentified bool
	// Redactor identifies the rules that stripped them; empty when
	// Deidentified is false.
	Redactor string
	// DataPolicy is the provider data policy every request carries (see
	// DataPolicy.String), "none" for an OpenRouter completer without one,
	// and empty for a provider that doesn't route between providers.
	DataPolicy string
}

// Completer sends structured completion requests to one model.
type Completer interface {
	// Complete returns the model's response, checked only to be JSON. The
	// provider constrains it to req.Schema, but callers decode it into their
	// own types and must still validate what they act on.
	Complete(ctx context.Context, req *Request) (json.RawMessage, error)
	Info() Info
}

// Validate checks the request's images are ones every provider can be
// sent. Each completer also refuses an image over its size limit
// (WithMaxImageBytes).
func (r *Request) Validate() error {
	if err := validateImages(r.Images); err != nil {
		return fmt.Errorf("llmclient: %w", err)
	}
	return nil
}

var errNotJSON = errors.New("llmclient: model output is not JSON")

var slotRe = regexp.MustCompile(`\{\{([a-z0-9_]+)\}\}`)

// SystemPrompt is System with its slots filled from SystemData. Values are
// put in as they are, in one pass, so a value holding "{{x}}" is not
// filled in turn.
func (r *Request) SystemPrompt() (string, error) {
	return fillSlots(r.System, r.SystemData)
}

func fillSlots(system string, data map[string]string) (string, error) {
	if data == nil {
		return system, nil
	}
	used := map[string]bool{}
	var missing []string
	out := slotRe.ReplaceAllStringFunc(system, func(slot string) string {
		name := slot[2 : len(slot)-2]
		v, ok := data[name]
		if !ok {
			missing = append(missing, name)
			return slot
		}
		used[name] = true
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("llmclient: system prompt slots with no data: %s", strings.Join(missing, ", "))
	}
	var unused []string
	for name := range data {
		if !used[name] {
			unused = append(unused, name)
		}
	}
	if len(unused) > 0 {
		// Data with nowhere to go would silently not reach the model.
		slices.Sort(unused)
		return "", fmt.Errorf("llmclient: system data with no slot in the system prompt: %s", strings.Join(unused, ", "))
	}
	return out, nil
}

// UnrestoredError is a de-identifying Completer's answer in which some
// string values still hold tokens it could not put the identifiers back
// into: the model made one up or mangled it. The rest of the answer is
// restored. Blanked is the answer with those values null, for a caller
// that would rather lose a field than the whole answer.
type UnrestoredError struct {
	Answer json.RawMessage
	// Pointers are the JSON Pointers (RFC 6901) of the values. They are
	// paths in the answer, never its values.
	Pointers []string
}

func (e *UnrestoredError) Error() string {
	return fmt.Sprintf("llmclient: answer values still hold tokens: %s", strings.Join(e.Pointers, ", "))
}

// Blanked is Answer with every value at Pointers set to null.
func (e *UnrestoredError) Blanked() (json.RawMessage, error) {
	dec := json.NewDecoder(strings.NewReader(string(e.Answer)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("llmclient: blank unrestored values: %w", err)
	}
	for _, p := range e.Pointers {
		var err error
		if v, err = setNull(v, p); err != nil {
			return nil, fmt.Errorf("llmclient: blank unrestored values: %w", err)
		}
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("llmclient: blank unrestored values: %w", err)
	}
	return out, nil
}

var pointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")

// setNull sets the value at JSON Pointer p in v to null.
func setNull(v any, p string) (any, error) {
	if p == "" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("JSON Pointer %q does not start with '/'", p)
	}
	parts := strings.Split(p[1:], "/")
	for i, part := range parts {
		parts[i] = pointerUnescaper.Replace(part)
	}
	cur := v
	for i, key := range parts {
		last := i == len(parts)-1
		switch c := cur.(type) {
		case map[string]any:
			if _, ok := c[key]; !ok {
				return nil, fmt.Errorf("JSON Pointer %q: no member %q", p, key)
			}
			if last {
				c[key] = nil
			} else {
				cur = c[key]
			}
		case []any:
			n, err := arrayIndex(key, len(c))
			if err != nil {
				return nil, fmt.Errorf("JSON Pointer %q: %w", p, err)
			}
			if last {
				c[n] = nil
			} else {
				cur = c[n]
			}
		default:
			return nil, fmt.Errorf("JSON Pointer %q: %q is not in an object or array", p, key)
		}
	}
	return v, nil
}

func arrayIndex(key string, n int) (int, error) {
	i, err := strconv.Atoi(key)
	if err != nil || i < 0 || strconv.Itoa(i) != key {
		return 0, fmt.Errorf("%q is not an array index", key)
	}
	if i >= n {
		return 0, fmt.Errorf("index %d is out of range", i)
	}
	return i, nil
}

// asJSON checks raw is JSON: a model that ignores the schema and answers in
// prose fails here, with the same error from every provider.
func asJSON(raw string) (json.RawMessage, error) {
	if !json.Valid([]byte(raw)) {
		return nil, errNotJSON
	}
	return json.RawMessage(raw), nil
}
