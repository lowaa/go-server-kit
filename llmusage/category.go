package llmusage

import (
	"fmt"
	"regexp"
	"strings"
)

// Tool categories. The set is fixed because it is a metric label; the only
// open-ended one is CategoryMCPPrefix+<server>, bounded by the MCP servers
// agents are configured with and by mcpServerPattern.
const (
	CategoryMCPPrefix = "mcp:"
	CategoryBash      = "bash"
	CategoryFileRead  = "file_read"
	CategoryFileEdit  = "file_edit"
	CategorySearch    = "search"
	CategoryWeb       = "web"
	CategorySubagent  = "subagent"
	CategoryOther     = "other"
)

var fixedCategories = map[string]bool{
	CategoryBash: true, CategoryFileRead: true, CategoryFileEdit: true, CategorySearch: true,
	CategoryWeb: true, CategorySubagent: true, CategoryOther: true,
}

var mcpServerPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidCategory reports whether c is one Collector.Categorize can return.
func ValidCategory(c string) bool {
	if server, ok := strings.CutPrefix(c, CategoryMCPPrefix); ok {
		return mcpServerPattern.MatchString(server)
	}
	return fixedCategories[c]
}

var claudeTools = map[string]string{
	"Bash":         CategoryBash,
	"BashOutput":   CategoryBash,
	"KillShell":    CategoryBash,
	"Read":         CategoryFileRead,
	"NotebookRead": CategoryFileRead,
	"Edit":         CategoryFileEdit,
	"MultiEdit":    CategoryFileEdit,
	"Write":        CategoryFileEdit,
	"NotebookEdit": CategoryFileEdit,
	"Grep":         CategorySearch,
	"Glob":         CategorySearch,
	"LS":           CategorySearch,
	"WebFetch":     CategoryWeb,
	"WebSearch":    CategoryWeb,
	"Task":         CategorySubagent,
	"Agent":        CategorySubagent,
}

var piTools = map[string]string{
	"bash":       CategoryBash,
	"powershell": CategoryBash,
	"read":       CategoryFileRead,
	"edit":       CategoryFileEdit,
	"write":      CategoryFileEdit,
	"grep":       CategorySearch,
	"find":       CategorySearch,
	"ls":         CategorySearch,
}

// reviewTools are a code-review harness's reviewer tools. Its git_* tools read
// repository content through fixed git queries, so they are file reads,
// not bash.
var reviewTools = map[string]string{
	"read_file": CategoryFileRead,
	"get_diff":  CategoryFileRead,
	"git_show":  CategoryFileRead,
	"git_log":   CategoryFileRead,
	"git_blame": CategoryFileRead,
	"list_dir":  CategorySearch,
	"grep":      CategorySearch,
}

// MCPServer is an MCP server of the app's own, named in CollectorOptions.
type MCPServer struct {
	// Name is what its tools appear under: mcp__<Name>__<tool>.
	Name string
	// PiTools are its tools as pi reports them. pi has no MCP client, so an
	// app's pi extension registers the server's tools as plain pi tools;
	// listed here, they count as the server's rather than as "other". A
	// tool the server adds later is "other" until it is listed.
	PiTools []string
}

// categorizer maps tool names to categories. It is built once, from the
// app's MCP servers, and never changes, so it needs no lock.
type categorizer struct {
	// piMCP maps a pi tool name to the category of the MCP server it stands
	// in for.
	piMCP map[string]string
}

func newCategorizer(servers []MCPServer) (*categorizer, error) {
	if len(servers) > MaxMCPServerLabels {
		return nil, fmt.Errorf("llmusage: %d MCP servers, more than the %d that get labels", len(servers), MaxMCPServerLabels)
	}
	c := &categorizer{piMCP: map[string]string{}}
	seen := map[string]bool{}
	for _, srv := range servers {
		if !mcpServerPattern.MatchString(srv.Name) {
			return nil, fmt.Errorf("llmusage: MCP server name %q is not a valid label", srv.Name)
		}
		// mcp:other is where servers past the label budget are counted.
		if srv.Name == LabelOther {
			return nil, fmt.Errorf("llmusage: MCP server name %q is the overflow label", srv.Name)
		}
		if seen[srv.Name] {
			return nil, fmt.Errorf("llmusage: MCP server %q is named twice", srv.Name)
		}
		seen[srv.Name] = true
		for _, tool := range srv.PiTools {
			// A built-in pi tool keeps its own category, so a server can't
			// claim one: "read" listed by mistake would hide every file read.
			if _, builtin := piTools[tool]; builtin {
				return nil, fmt.Errorf("llmusage: MCP server %q lists pi's own tool %q", srv.Name, tool)
			}
			// An mcp__ name is parsed as its own server's before PiTools
			// are looked at, so listing one would do nothing.
			if strings.HasPrefix(tool, "mcp__") {
				return nil, fmt.Errorf("llmusage: MCP server %q lists %q, an MCP tool name, as a pi tool", srv.Name, tool)
			}
			if other, taken := c.piMCP[tool]; taken {
				return nil, fmt.Errorf("llmusage: pi tool %q is listed by %q and %q", tool, strings.TrimPrefix(other, CategoryMCPPrefix), srv.Name)
			}
			c.piMCP[tool] = CategoryMCPPrefix + srv.Name
		}
	}
	return c, nil
}

// categorize maps a raw tool name, as the harness reported it, to its
// category and its name within that category: "mcp__tickets__get" is
// ("mcp:tickets", "get"); everything else keeps its name. A tool it doesn't
// know is CategoryOther.
func (c *categorizer) categorize(harness Harness, toolName string) (category, tool string) {
	if rest, ok := strings.CutPrefix(toolName, "mcp__"); ok {
		server, name, found := strings.Cut(rest, "__")
		if found && name != "" && mcpServerPattern.MatchString(server) {
			return CategoryMCPPrefix + server, name
		}
		return CategoryOther, toolName
	}
	var table map[string]string
	switch harness {
	case HarnessClaude:
		table = claudeTools
	case HarnessPi:
		if category, ok := c.piMCP[toolName]; ok {
			return category, toolName
		}
		table = piTools
	case HarnessReview:
		table = reviewTools
	}
	if category, ok := table[toolName]; ok {
		return category, toolName
	}
	return CategoryOther, toolName
}
