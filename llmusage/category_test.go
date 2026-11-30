package llmusage_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	llmusage "github.com/lowaa/go-server-kit/llmusage"
)

// ticketsServer is an app's own MCP server, with a pi extension that
// registers two of its tools as plain pi tools.
var ticketsServer = llmusage.MCPServer{Name: "tickets", PiTools: []string{"ticket_get", "chat_post"}}

func collectorWith(t *testing.T, servers ...llmusage.MCPServer) *llmusage.Collector {
	t.Helper()
	c, err := llmusage.NewCollector(&llmusage.CollectorOptions{Models: testPrices, MCPServers: servers})
	require.NoError(t, err)
	return c
}

func TestCategorize(t *testing.T) {
	type tc struct {
		harness  llmusage.Harness
		name     string
		category string
		tool     string
	}
	var cases []tc
	same := func(h llmusage.Harness, category string, names ...string) {
		for _, n := range names {
			cases = append(cases, tc{h, n, category, n})
		}
	}

	same(llmusage.HarnessClaude, llmusage.CategoryBash, "Bash", "BashOutput", "KillShell")
	same(llmusage.HarnessClaude, llmusage.CategoryFileRead, "Read", "NotebookRead")
	same(llmusage.HarnessClaude, llmusage.CategoryFileEdit, "Edit", "MultiEdit", "Write", "NotebookEdit")
	same(llmusage.HarnessClaude, llmusage.CategorySearch, "Grep", "Glob", "LS")
	same(llmusage.HarnessClaude, llmusage.CategoryWeb, "WebFetch", "WebSearch")
	same(llmusage.HarnessClaude, llmusage.CategorySubagent, "Task", "Agent")
	same(llmusage.HarnessClaude, llmusage.CategoryOther, "TodoWrite", "ToolSearch", "ticket_get")

	same(llmusage.HarnessPi, llmusage.CategoryBash, "bash", "powershell")
	same(llmusage.HarnessPi, llmusage.CategoryFileRead, "read")
	same(llmusage.HarnessPi, llmusage.CategoryFileEdit, "edit", "write")
	same(llmusage.HarnessPi, llmusage.CategorySearch, "grep", "find", "ls")
	same(llmusage.HarnessPi, llmusage.CategoryOther, "Bash", "chat_read")
	same(llmusage.HarnessPi, "mcp:tickets", "ticket_get", "chat_post")

	same(llmusage.HarnessReview, llmusage.CategoryFileRead, "read_file", "get_diff", "git_show", "git_log", "git_blame")
	same(llmusage.HarnessReview, llmusage.CategorySearch, "list_dir", "grep")
	same(llmusage.HarnessReview, llmusage.CategoryOther, "submit_review", "record_finding")
	same(llmusage.HarnessApp, llmusage.CategoryOther, "search_orders", "Read", "bash")

	for _, h := range []llmusage.Harness{llmusage.HarnessClaude, llmusage.HarnessPi, llmusage.HarnessReview} {
		cases = append(cases,
			tc{h, "mcp__tickets__ticket_get", "mcp:tickets", "ticket_get"},
			tc{h, "mcp__claude_ai_Claude_Docs__batch", "mcp:claude_ai_Claude_Docs", "batch"},
			tc{h, "mcp__playwright__browser_click", "mcp:playwright", "browser_click"},
			tc{h, "mcp__noseparator", llmusage.CategoryOther, "mcp__noseparator"},
			tc{h, "mcp__server__", llmusage.CategoryOther, "mcp__server__"},
			tc{h, "mcp__bad server__x", llmusage.CategoryOther, "mcp__bad server__x"},
		)
	}

	collector := collectorWith(t, ticketsServer)
	for _, c := range cases {
		t.Run(string(c.harness)+"/"+c.name, func(t *testing.T) {
			category, tool := collector.Categorize(c.harness, c.name)
			assert.Equal(t, c.category, category)
			assert.Equal(t, c.tool, tool)
			assert.True(t, llmusage.ValidCategory(category), "category %q", category)
		})
	}
}

func TestCategorize_UnknownHarnessFallsToOther(t *testing.T) {
	category, tool := collectorWith(t, ticketsServer).Categorize("codex", "ticket_get")
	assert.Equal(t, llmusage.CategoryOther, category)
	assert.Equal(t, "ticket_get", tool)
}

// An app that names no MCP servers has no pi tools standing in for one, and
// an MCP tool is still its server's.
func TestCategorize_WithoutTheAppsServersAPiToolIsOther(t *testing.T) {
	c := collectorWith(t)
	category, _ := c.Categorize(llmusage.HarnessPi, "ticket_get")
	assert.Equal(t, llmusage.CategoryOther, category)
	category, _ = c.Categorize(llmusage.HarnessClaude, "mcp__tickets__ticket_get")
	assert.Equal(t, "mcp:tickets", category)
}

func TestNewCollector_RefusesMCPServersItCannotLabel(t *testing.T) {
	tooMany := make([]llmusage.MCPServer, llmusage.MaxMCPServerLabels+1)
	for i := range tooMany {
		tooMany[i].Name = fmt.Sprintf("s%d", i)
	}
	for name, tc := range map[string]struct {
		servers []llmusage.MCPServer
		want    string
	}{
		"bad name":          {[]llmusage.MCPServer{{Name: "bad name"}}, `"bad name" is not a valid label`},
		"empty name":        {[]llmusage.MCPServer{{Name: ""}}, `"" is not a valid label`},
		"named twice":       {[]llmusage.MCPServer{ticketsServer, {Name: "tickets"}}, `"tickets" is named twice`},
		"pi's own tool":     {[]llmusage.MCPServer{{Name: "files", PiTools: []string{"read"}}}, `lists pi's own tool "read"`},
		"a tool two claim":  {[]llmusage.MCPServer{ticketsServer, {Name: "chat", PiTools: []string{"chat_post"}}}, `"chat_post" is listed by "tickets" and "chat"`},
		"too many":          {tooMany, "more than the 32 that get labels"},
		"the overflow name": {[]llmusage.MCPServer{{Name: "other"}}, `"other" is the overflow label`},
		"an MCP tool name":  {[]llmusage.MCPServer{{Name: "tickets", PiTools: []string{"mcp__vendor__get"}}}, `"mcp__vendor__get", an MCP tool name`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := llmusage.NewCollector(&llmusage.CollectorOptions{Models: testPrices, MCPServers: tc.servers})
			require.ErrorContains(t, err, tc.want)
		})
	}
	_, err := llmusage.NewCollector(&llmusage.CollectorOptions{Models: testPrices, MCPServers: tooMany[:llmusage.MaxMCPServerLabels]})
	assert.NoError(t, err, "exactly the label budget is fine")
}

func TestValidCategory(t *testing.T) {
	cases := []struct {
		category string
		want     bool
	}{
		{"bash", true},
		{"file_read", true},
		{"file_edit", true},
		{"search", true},
		{"web", true},
		{"subagent", true},
		{"other", true},
		{"mcp:tickets", true},
		{"mcp:a_B-9", true},
		{"", false},
		{"mcp:", false},
		{"MCP:x", false},
		{"bash2", false},
		{"mcp:a b", false},
	}
	for _, c := range cases {
		t.Run(c.category, func(t *testing.T) {
			assert.Equal(t, c.want, llmusage.ValidCategory(c.category))
		})
	}
}
