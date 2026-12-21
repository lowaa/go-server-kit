package llmusagetest

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	llmusage "github.com/lowaa/go-server-kit/llmusage"
)

func TestSample_CountsScaleWithN(t *testing.T) {
	r := Sample("anthropic", "claude-opus-5-5", 3)

	assert.NoError(t, r.Validate())
	assert.Equal(t, int64(3), r.Requests)
	assert.Equal(t, int64(300), r.InputTokens)
	assert.Equal(t, int64(150), r.OutputTokens)
	assert.Equal(t, int64(3000), r.CacheReadTokens)
	assert.Equal(t, int64(600), r.CacheWriteTokens)
	assert.Equal(t, int64(30), r.ReasoningTokens)
	assert.Equal(t, 3*time.Minute, r.EndedAt.Sub(r.StartedAt))
}

// A store may return records and tools in any order, so normalize has to
// bring every order to the same one, whichever field tells two apart.
func TestNormalize_AnyOrderComesOutTheSame(t *testing.T) {
	record := func(provider, model string, harness llmusage.Harness, billing llmusage.BillingMode) llmusage.Record {
		r := Sample(provider, model, 1)
		r.Harness, r.BillingMode = harness, billing
		return *r
	}
	// In the order normalize gives, each differing from the one before it
	// in a more significant field, the less significant ones going down.
	sorted := []llmusage.Record{
		record("a", "a", "a", "a"),
		record("a", "a", "a", "z"),
		record("a", "a", "z", "a"),
		record("a", "z", "a", "a"),
		record("z", "a", "a", "a"),
	}
	sorted[0].Tools = []llmusage.ToolUsage{
		{Tool: "Bash", Command: "cat"}, {Tool: "Bash", Command: "ls"}, {Tool: "Read"}, {Tool: "Write"},
	}

	for shift := range sorted {
		shuffled := append(cloneAll(sorted[shift:]), cloneAll(sorted[:shift])...)
		for range 2 {
			assert.Equal(t, sorted, normalize(shuffled))
			slices.Reverse(shuffled)
			for i := range shuffled {
				slices.Reverse(shuffled[i].Tools)
			}
		}
	}
}

func TestNormalize_EmptyListsAndTimeZones(t *testing.T) {
	want := *Sample("anthropic", "claude-opus-5-5", 1)
	got := *want.Clone()
	got.Tools = []llmusage.ToolUsage{}
	zone := time.FixedZone("elsewhere", 3600)
	got.StartedAt, got.EndedAt = got.StartedAt.In(zone), got.EndedAt.In(zone)

	assert.Equal(t, []llmusage.Record{want}, normalize([]llmusage.Record{got}))
	assert.Nil(t, normalize([]llmusage.Record{}))
}
