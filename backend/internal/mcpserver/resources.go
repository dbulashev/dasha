package mcpserver

import (
	"context"
	"embed"
	"fmt"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Reference material for the model; never triggers outbound calls.
//
//go:embed kb
var kbFS embed.FS

const kbDefaultLang = "en"

// The language set is the prompt texts map keys, so CLI, server and resources agree.
func validLang(lang string) bool {
	_, ok := texts[lang]

	return ok
}

func SupportedLangs() []string {
	langs := make([]string, 0, len(texts))
	for l := range texts {
		langs = append(langs, l)
	}

	slices.Sort(langs)

	return langs
}

// The Description is the only nudge a weak model gets, so it names the tools whose
// output the resource explains.
func registerResources(s *mcp.Server, lang string) {
	for _, r := range []struct {
		name, title, desc string
	}{
		{
			"health-rules", "Health score rules & thresholds",
			"Read before interpreting get_health_score / get_health_recommendations results: " +
				"every rule ID with its LOW/MED/HIGH thresholds, category weights, the critical " +
				"score ceiling and the first action to take per rule.",
		},
		{
			"wait-events", "Wait events glossary",
			"Read before interpreting wait_events results: what each PostgreSQL wait event " +
				"class and frequent event means, and which tool to call next.",
		},
		{
			"schema-checks", "Schema check reference",
			"Read before interpreting schema_lint results: what each check code means, " +
				"which params it fills, what the defect leads to and what the first action " +
				"is — including the two cases where the obvious fix is the wrong one.",
		},
		{
			"index-advisor", "Reading index_advisor results",
			"Read before interpreting index_advisor results: why a candidate is not yet a " +
				"recommendation, what weight_pct is (the size of the problem, never a predicted gain), " +
				"what each warning and not_parsed code means, and which gaps make an empty candidate " +
				"list something other than a clean bill of health.",
		},
		{
			"pg-stat-io", "Reading pg_stat_io",
			"Read before interpreting io_summary / io_trend results: which counters are not I/O " +
				"(hits), which look alarming but are normal (evictions under bulkread), which are " +
				"genuinely anomalous (fsyncs on a client backend), what each context and object means, " +
				"and what an empty or incomplete result actually says.",
		},
		{
			"log-plans", "Reading plans from the logs",
			"Read before interpreting plan_insights / query_plans / plan_regressions results: why the " +
				"plans describe the slow tail and not the workload, what a partial window forbids, what " +
				"each empty_reason and configuration flag means, every finding code with its threshold " +
				"and first action, and when a regression ratio can be quoted.",
		},
		{
			"workflow", "Diagnostic workflows",
			"Read when unsure which tool to call next: complaint-to-tool-chain playbooks " +
				"(slow database, everything hangs, disk filling, replica lag, app errors, fleet " +
				"triage) and API care rules (rate limits, result size).",
		},
	} {
		uri := "dasha://kb/" + r.name

		s.AddResource(&mcp.Resource{ //nolint:exhaustruct
			URI:         uri,
			Name:        r.name,
			Title:       r.title,
			Description: r.desc,
			MIMEType:    "text/markdown",
		}, kbHandler(uri, lang+"/"+r.name+".md"))
	}
}

// Files are immutable compile-time assets, so a repeat read is a map lookup.
var kbCache sync.Map // path -> string

func kbHandler(uri, path string) mcp.ResourceHandler {
	return func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		text, ok := kbCache.Load(path)
		if !ok {
			b, err := kbFS.ReadFile("kb/" + path)
			if err != nil {
				return nil, fmt.Errorf("mcp: read kb resource %s: %w", uri, err)
			}

			text, _ = kbCache.LoadOrStore(path, string(b))
		}

		return &mcp.ReadResourceResult{ //nolint:exhaustruct
			Contents: []*mcp.ResourceContents{
				{URI: uri, MIMEType: "text/markdown", Text: text.(string)}, //nolint:exhaustruct
			},
		}, nil
	}
}
