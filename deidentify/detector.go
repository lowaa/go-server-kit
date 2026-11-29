package deidentify

import (
	"context"
	"fmt"
	"regexp"
)

// EntityType names the kind of identifier a token stands for. It is the
// TYPE in a token [TYPE_N]: upper case letters, words joined by '_'.
type EntityType string

const (
	Person   EntityType = "PERSON"
	Email    EntityType = "EMAIL"
	Phone    EntityType = "PHONE"
	DOB      EntityType = "DOB"
	Address  EntityType = "ADDRESS"
	URL      EntityType = "URL"
	MRN      EntityType = "MRN"
	Medicare EntityType = "MEDICARE"
	IHI      EntityType = "IHI"
	LabNo    EntityType = "LAB_NUMBER"
	// Organisation and Place are named where naming them says who the
	// person is or where they are: their workplace, school, clinic, town.
	Organisation EntityType = "ORGANISATION"
	Place        EntityType = "PLACE"
	// Literal is text in the input that looks like a token. It is replaced
	// like an identifier, so that every bracketed token in stripped text is
	// one the session issued, and restored verbatim.
	Literal EntityType = "LITERAL"
)

// builtinTypes are the types this module's own detectors issue, plus
// Literal. They are always token-shaped as far as a session is concerned.
var builtinTypes = []EntityType{Person, Email, Phone, DOB, Address, URL, MRN, Medicare, IHI, LabNo, Organisation, Place, Literal}

var entityTypeRe = regexp.MustCompile(`^[A-Z]+(?:_[A-Z]+)*$`)

func (t EntityType) validate() error {
	if !entityTypeRe.MatchString(string(t)) {
		return fmt.Errorf("entity type %q is not upper case words joined by '_'", string(t))
	}
	return nil
}

// Span is a detected identifier: the byte range text[Start:End].
type Span struct {
	Start int
	End   int
	Type  EntityType
}

// Detector finds identifiers in text.
//
// A detector sees the text it is given, so it must not keep, log or put any
// of it into the errors it returns: the caller passes those errors on.
//
// One detector serves every session of a Redactor, so Detect must be safe
// for concurrent use.
type Detector interface {
	// ID names the detector and its rules, e.g. "labels/1". It goes into
	// Redactor.Version, so change it whenever what the detector finds
	// changes.
	ID() string
	// Types are every EntityType the detector can return.
	Types() []EntityType
	// Detect returns the identifiers in text, in any order; they may
	// overlap.
	Detect(ctx context.Context, text string) ([]Span, error)
}

// BatchDetector is a Detector that does better asked once about several
// texts than once per text: a model, say, which costs a call each time.
// Session.StripJSON asks it about all of a JSON value's strings at once.
type BatchDetector interface {
	Detector
	// DetectBatch returns the spans in each of texts: one slice per text,
	// in the order given, each in that text's own offsets.
	DetectBatch(ctx context.Context, texts []string) ([][]Span, error)
}
