package sectest_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lowaa/go-server-kit/sectest"
)

// recordingT stands in for a testing.T, recording what Assert reports.
type recordingT struct {
	testing.TB
	errors []string
	logs   []string
}

func (r *recordingT) Helper() {}

func (r *recordingT) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func (r *recordingT) Error(args ...any) { r.errors = append(r.errors, fmt.Sprint(args...)) }

func (r *recordingT) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

func TestAssertFailsOncePerBrokenGuarantee(t *testing.T) {
	r := &sectest.Report{}
	r.Add("first", true, "")
	r.Addf("second", false, "saw %d", 2)
	other := &sectest.Report{}
	other.Add("third", false, "saw 3")
	r.Merge(other)

	rt := &recordingT{}
	r.Assert(rt)
	assert.Equal(t, []string{"guarantee broken: second: saw 2", "guarantee broken: third: saw 3"}, rt.errors)
	assert.Equal(t, []string{"ok: first"}, rt.logs)
}

func TestAssertFailsAnEmptyReport(t *testing.T) {
	rt := &recordingT{}
	(&sectest.Report{}).Assert(rt)
	assert.Equal(t, []string{"sectest: nothing was checked"}, rt.errors)
}
