package llmusage_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmusage "github.com/lowaa/go-server-kit/llmusage"
	"github.com/lowaa/go-server-kit/llmusage/llmusagetest"
)

func ptr(v int64) *int64 { return &v }

func withTools(r *llmusage.Record, tools ...llmusage.ToolUsage) *llmusage.Record {
	r.Tools = tools
	return r
}

func TestDelta_FirstReportIsTheWholeRecord(t *testing.T) {
	r := withTools(llmusagetest.Sample("anthropic", "claude-opus-5-5", 3),
		llmusage.ToolUsage{Tool: "Bash", Command: "ls", Calls: 2, DurationMs: 10, ResultBytes: 50})
	d, err := llmusage.Delta(nil, r)
	require.NoError(t, err)
	assert.Equal(t, r, d)
	d.Tools[0].Calls = 99
	assert.Equal(t, int64(2), r.Tools[0].Calls, "the delta doesn't share the record's tools")
}

func TestDelta_SubtractsEveryCount(t *testing.T) {
	old := llmusagetest.Sample("anthropic", "claude-opus-5-5", 2)
	old.ReportedCostMicros, old.EstimatedCostMicros = ptr(100), ptr(1000)
	old.Tools = []llmusage.ToolUsage{
		{Tool: "Bash", Command: "git status", Calls: 2, Errors: 1, DurationMs: 20, ResultBytes: 200},
		{Tool: "Read", Calls: 4, DurationMs: 8, ResultBytes: 4000},
	}
	cur := llmusagetest.Sample("anthropic", "claude-opus-5-5", 5)
	cur.ReportedCostMicros, cur.EstimatedCostMicros = ptr(250), ptr(2500)
	cur.Tools = []llmusage.ToolUsage{
		{Tool: "Bash", Command: "git status", Calls: 3, Errors: 1, DurationMs: 35, ResultBytes: 260},
		{Tool: "Bash", Command: "go test", Calls: 1, DurationMs: 900, ResultBytes: 30},
		{Tool: "Read", Calls: 4, DurationMs: 8, ResultBytes: 4000},
	}

	d, err := llmusage.Delta(old, cur)
	require.NoError(t, err)

	assert.Equal(t, int64(3), d.Requests)
	assert.Equal(t, int64(300), d.InputTokens)
	assert.Equal(t, int64(150), d.OutputTokens)
	assert.Equal(t, int64(3000), d.CacheReadTokens)
	assert.Equal(t, int64(600), d.CacheWriteTokens)
	assert.Equal(t, int64(30), d.ReasoningTokens)
	assert.Equal(t, ptr(150), d.ReportedCostMicros)
	assert.Equal(t, ptr(1500), d.EstimatedCostMicros)
	assert.Equal(t, []llmusage.ToolUsage{
		{Tool: "Bash", Command: "git status", Calls: 1, DurationMs: 15, ResultBytes: 60},
		{Tool: "Bash", Command: "go test", Calls: 1, DurationMs: 900, ResultBytes: 30},
	}, d.Tools, "unchanged tools are left out, new ones come in whole")
	assert.False(t, d.Shrank())
	assert.False(t, d.IsZero())
	assert.Equal(t, cur.EndedAt, d.EndedAt)
	assert.Equal(t, int64(2), old.Requests, "the inputs are untouched")
	assert.Equal(t, int64(5), cur.Requests)
}

func TestDelta_RepeatIsZero(t *testing.T) {
	r := withTools(llmusagetest.Sample("anthropic", "claude-opus-5-5", 3),
		llmusage.ToolUsage{Tool: "Bash", Command: "ls", Calls: 2})
	r.ReportedCostMicros = ptr(7)
	d, err := llmusage.Delta(r, r.Clone())
	require.NoError(t, err)
	assert.True(t, d.IsZero())
	assert.False(t, d.Shrank())
}

func TestDelta_Costs(t *testing.T) {
	for name, tc := range map[string]struct {
		old, new, want *int64
	}{
		"neither has one":   {nil, nil, nil},
		"first appears":     {nil, ptr(40), ptr(40)},
		"grows":             {ptr(10), ptr(40), ptr(30)},
		"disappears shrank": {ptr(10), nil, ptr(-10)},
	} {
		t.Run(name, func(t *testing.T) {
			old := llmusagetest.Sample("openrouter", "anthropic/claude-opus-5.5", 1)
			cur := llmusagetest.Sample("openrouter", "anthropic/claude-opus-5.5", 1)
			old.ReportedCostMicros, cur.ReportedCostMicros = tc.old, tc.new
			d, err := llmusage.Delta(old, cur)
			require.NoError(t, err)
			assert.Equal(t, tc.want, d.ReportedCostMicros)
		})
	}
}

func TestDelta_Shrink(t *testing.T) {
	big := withTools(llmusagetest.Sample("anthropic", "claude-opus-5-5", 5),
		llmusage.ToolUsage{Tool: "Bash", Command: "ls", Calls: 2},
		llmusage.ToolUsage{Tool: "Read", Calls: 1, ResultBytes: 10})

	t.Run("counts", func(t *testing.T) {
		d, err := llmusage.Delta(big, llmusagetest.Sample("anthropic", "claude-opus-5-5", 4))
		require.NoError(t, err)
		assert.True(t, d.Shrank())
		assert.Equal(t, int64(-1), d.Requests)
	})
	t.Run("a tool vanished", func(t *testing.T) {
		cur := withTools(llmusagetest.Sample("anthropic", "claude-opus-5-5", 6),
			llmusage.ToolUsage{Tool: "Bash", Command: "ls", Calls: 3})
		d, err := llmusage.Delta(big, cur)
		require.NoError(t, err)
		assert.True(t, d.Shrank())
		assert.Contains(t, d.Tools, llmusage.ToolUsage{Tool: "Read", Calls: -1, ResultBytes: -10})
	})
	t.Run("one tool field", func(t *testing.T) {
		cur := big.Clone()
		cur.Tools[1].ResultBytes = 9
		d, err := llmusage.Delta(big, cur)
		require.NoError(t, err)
		assert.True(t, d.Shrank())
	})
}

// Vanished tools come out of a map, so only the sort gives them an order.
func TestDelta_ToolsAreSortedAndVanishedOnesNegated(t *testing.T) {
	old := withTools(llmusagetest.Sample("anthropic", "claude-opus-5-5", 1),
		llmusage.ToolUsage{Tool: "Write", Calls: 1},
		llmusage.ToolUsage{Tool: "Bash", Command: "ls", Calls: 2, Errors: 3, DurationMs: 4, ResultBytes: 5},
		llmusage.ToolUsage{Tool: "Bash", Command: "cat", Calls: 6},
		llmusage.ToolUsage{Tool: "Read", Calls: 7},
		llmusage.ToolUsage{Tool: "Bash", Command: "awk", Calls: 8})
	d, err := llmusage.Delta(old, llmusagetest.Sample("anthropic", "claude-opus-5-5", 1))
	require.NoError(t, err)
	assert.Equal(t, []llmusage.ToolUsage{
		{Tool: "Bash", Command: "awk", Calls: -8},
		{Tool: "Bash", Command: "cat", Calls: -6},
		{Tool: "Bash", Command: "ls", Calls: -2, Errors: -3, DurationMs: -4, ResultBytes: -5},
		{Tool: "Read", Calls: -7},
		{Tool: "Write", Calls: -1},
	}, d.Tools)
}

// Any one count or cost going down is a shrink, and any one that isn't
// nought is a delta to add, whatever the others say.
func TestDelta_EachFieldAloneDecides(t *testing.T) {
	fields := map[string]func(r *llmusage.Record, v int64){
		"requests":           func(r *llmusage.Record, v int64) { r.Requests = v },
		"input tokens":       func(r *llmusage.Record, v int64) { r.InputTokens = v },
		"output tokens":      func(r *llmusage.Record, v int64) { r.OutputTokens = v },
		"cache read tokens":  func(r *llmusage.Record, v int64) { r.CacheReadTokens = v },
		"cache write tokens": func(r *llmusage.Record, v int64) { r.CacheWriteTokens = v },
		"reasoning tokens":   func(r *llmusage.Record, v int64) { r.ReasoningTokens = v },
		"reported cost":      func(r *llmusage.Record, v int64) { r.ReportedCostMicros = &v },
		"estimated cost":     func(r *llmusage.Record, v int64) { r.EstimatedCostMicros = &v },
		"tool calls":         func(r *llmusage.Record, v int64) { r.Tools = []llmusage.ToolUsage{{Tool: "Read", Calls: v}} },
		"tool errors":        func(r *llmusage.Record, v int64) { r.Tools = []llmusage.ToolUsage{{Tool: "Read", Errors: v}} },
		"tool duration":      func(r *llmusage.Record, v int64) { r.Tools = []llmusage.ToolUsage{{Tool: "Read", DurationMs: v}} },
		"tool result bytes":  func(r *llmusage.Record, v int64) { r.Tools = []llmusage.ToolUsage{{Tool: "Read", ResultBytes: v}} },
	}
	for name, set := range fields {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				value  int64
				shrank bool
			}{{-1, true}, {1, false}, {0, false}} {
				d := &llmusage.Record{}
				set(d, tc.value)
				assert.Equal(t, tc.shrank, d.Shrank(), "Shrank with %d", tc.value)
				// Delta leaves unchanged tools out, so a listed one is a change.
				assert.Equal(t, tc.value == 0 && len(d.Tools) == 0, d.IsZero(), "IsZero with %d", tc.value)
			}
		})
	}
}

func TestDelta_KeyMismatch(t *testing.T) {
	_, err := llmusage.Delta(
		llmusagetest.Sample("anthropic", "claude-opus-5-5", 1),
		llmusagetest.Sample("anthropic", "claude-sonnet-5-5", 1))
	assert.ErrorIs(t, err, llmusage.ErrKeyMismatch)
}
