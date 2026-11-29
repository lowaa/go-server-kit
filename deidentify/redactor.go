package deidentify

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Version is the version of this module's own rules: token format, span
// merging and the built-in detectors. Redactor.Version adds the detectors a
// Redactor was built with.
const Version = "2"

// Options configures a Redactor.
type Options struct {
	// Detectors find identifiers in every text a session strips, alongside
	// the session's known values. RuleDetectors is the rule-based set.
	Detectors []Detector
}

// Redactor holds the detector configuration. It is safe for concurrent use
// and is shared between requests; each request gets its own Session.
type Redactor struct {
	detectors []*declared
	// types is every type a token can have: the built-in ones and every
	// detector's.
	types   map[EntityType]bool
	version string
}

// declared is a detector with the types it declared, which are all it may
// return.
type declared struct {
	Detector
	types map[EntityType]bool
}

func declare(d Detector) (*declared, error) {
	types := map[EntityType]bool{}
	for _, t := range d.Types() {
		if err := t.validate(); err != nil {
			return nil, err
		}
		if t == Literal {
			return nil, fmt.Errorf("%s is reserved for token-like text in the input", Literal)
		}
		types[t] = true
	}
	return &declared{Detector: d, types: types}, nil
}

// New checks the detectors and builds a Redactor over them.
func New(opts *Options) (*Redactor, error) {
	if opts == nil {
		return nil, errors.New("deidentify: nil options")
	}
	types := map[EntityType]bool{}
	for _, t := range builtinTypes {
		types[t] = true
	}
	ids := []string{knownDetectorID}
	seen := map[string]bool{knownDetectorID: true}
	var detectors []*declared
	for i, d := range opts.Detectors {
		if d == nil {
			return nil, fmt.Errorf("deidentify: detector %d is nil", i)
		}
		id := d.ID()
		if id == "" || seen[id] {
			return nil, fmt.Errorf("deidentify: detector %d has an empty or repeated ID %q", i, id)
		}
		seen[id] = true
		ids = append(ids, id)
		dd, err := declare(d)
		if err != nil {
			return nil, fmt.Errorf("deidentify: detector %q: %w", id, err)
		}
		for t := range dd.types {
			types[t] = true
		}
		detectors = append(detectors, dd)
	}
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return &Redactor{
		detectors: detectors,
		types:     types,
		version:   Version + "+" + hex.EncodeToString(sum[:6]),
	}, nil
}

// Version identifies this module's rules and the Redactor's detectors, for
// a caller to record which redactor produced a result.
func (r *Redactor) Version() string { return r.version }

// KnownValue is an identifier the caller already knows is in the text,
// such as the user's own name or email.
type KnownValue struct {
	Type  EntityType
	Value string
}

// NewSession starts a session for one request. Known values are matched
// case-insensitively, at word boundaries, in everything the session strips;
// a value with fewer than two letters or digits is skipped, as it would
// match everywhere.
func (r *Redactor) NewSession(known ...KnownValue) (*Session, error) {
	for i, k := range known {
		if !r.types[k.Type] || k.Type == Literal {
			return nil, fmt.Errorf("deidentify: known value %d has type %q, which no detector issues", i, string(k.Type))
		}
	}
	kd, err := declare(newKnownDetector(known))
	if err != nil {
		return nil, fmt.Errorf("deidentify: known values: %w", err)
	}
	return newSession(r, kd), nil
}
