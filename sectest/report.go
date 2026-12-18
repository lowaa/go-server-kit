// Package sectest checks an app's security guarantees from its own tests,
// in-process: the headers and cookies its responses carry here, the
// session and CSRF refusals in auth/authn/authntest, tenant isolation in
// db/dbtest. Every check returns a Report naming each guarantee it
// checked, so a failing test says which one broke.
package sectest

import (
	"fmt"
	"testing"
)

// Check is one guarantee a helper checked, and what it saw.
type Check struct {
	// Guarantee names what was checked, e.g. "GET /api/me: refuses an
	// expired token (cookie)".
	Guarantee string
	Passed    bool
	// Detail is what was seen, so a failure needs no rerun to explain.
	Detail string
}

// Report is what a helper checked. Helpers return one rather than failing
// a test themselves, so a report can be read -- and the helpers tested --
// without a testing.T.
type Report struct {
	checks []*Check
}

// Add records one check.
func (r *Report) Add(guarantee string, passed bool, detail string) {
	r.checks = append(r.checks, &Check{Guarantee: guarantee, Passed: passed, Detail: detail})
}

// Addf records one check, its detail formatted.
func (r *Report) Addf(guarantee string, passed bool, format string, args ...any) {
	r.Add(guarantee, passed, fmt.Sprintf(format, args...))
}

// Merge appends other's checks to r.
func (r *Report) Merge(other *Report) {
	r.checks = append(r.checks, other.checks...)
}

// Checks is every check, in the order it ran.
func (r *Report) Checks() []*Check { return r.checks }

// Failed is every check that did not pass.
func (r *Report) Failed() []*Check {
	var failed []*Check
	for _, c := range r.checks {
		if !c.Passed {
			failed = append(failed, c)
		}
	}
	return failed
}

// Assert logs every check and fails t once per broken guarantee. A report
// with no checks fails too: a helper given nothing to check proves
// nothing, and an app whose route list came back empty must not pass.
func (r *Report) Assert(t testing.TB) {
	t.Helper()
	if len(r.checks) == 0 {
		t.Error("sectest: nothing was checked")
		return
	}
	for _, c := range r.checks {
		if c.Passed {
			t.Logf("ok: %s", c.Guarantee)
			continue
		}
		t.Errorf("guarantee broken: %s: %s", c.Guarantee, c.Detail)
	}
}
