//go:build linux || darwin

package mcptools

import (
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/testutil"
)

const geminiTestModel = "gemini-3.8-flash-high"

// Mutation guards: agy_usage must consume models, return mappings on the wire
// from the same snapshot, and reject oversized mapping requests before a probe.
func TestUsageModelMappingsOverMCP(t *testing.T) {
	fake := quotaFake(0.5)
	fake.Usage = append(fake.Usage, testutil.FakeQuotaGroup{Name: "Gemini 4 Argon", Buckets: []testutil.FakeQuotaBucket{
		{ID: "weekly", Window: "weekly", RemainingFraction: 0.9, ResetTime: "2099-01-01T00:00:00Z"},
	}})
	mgr, _ := newTestManagerCfg(t, fake, func(c *config.Config) {})
	cs := connect(t, mgr, nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyUsage, Arguments: map[string]any{
		"models": []string{"gemini-3.8-flash-medium", "gemini-4-argon", "unknown"},
	}})
	if err != nil || res.IsError {
		t.Fatalf("mapping call: %+v, %v", res, err)
	}
	out := structuredMap(t, res)
	groups, ok := out["model_groups"].([]any)
	if !ok || len(groups) != 3 {
		t.Fatalf("missing mappings: %+v", out)
	}
	for i, want := range []string{"Gemini Models", "Gemini 4 Argon", ""} {
		item := structMap(t, groups[i])
		if want == "" {
			if item["group"] != nil || item["status"] != "unknown" {
				t.Fatalf("unknown mapping guessed a group: %+v", item)
			}
		} else if item["group"] != want || item["status"] != "exact" {
			t.Fatalf("model %d mapping: %+v", i, item)
		}
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyUsage})
	if err != nil || res.IsError {
		t.Fatalf("unmapped call: %+v, %v", res, err)
	}
	if items, ok := structuredMap(t, res)["model_groups"].([]any); !ok || len(items) != 0 {
		t.Fatalf("omitted models must return an empty array: %+v", res)
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyUsage, Arguments: map[string]any{"models": make([]string, 129)},
	})
	if err != nil || !res.IsError {
		t.Fatalf("oversized models were not rejected: %+v, %v", res, err)
	}
}

func quotaFake(remaining float64) testutil.FakeAgy {
	return testutil.FakeAgy{
		Stdout: "REVIEW OK",
		Usage: []testutil.FakeQuotaGroup{
			{Name: "Gemini Models", Buckets: []testutil.FakeQuotaBucket{
				{ID: "5h", Name: "5h limit", Window: "5h", RemainingFraction: remaining, ResetTime: "2099-01-01T00:00:00Z"},
				{ID: "weekly", Name: "Weekly limit", Window: "weekly", RemainingFraction: 0.68, ResetTime: "2099-01-05T00:00:00Z"},
			}},
			{Name: "Claude and GPT Models", Buckets: []testutil.FakeQuotaBucket{
				{ID: "5h", Name: "5h limit", Window: "5h", RemainingFraction: 1, ResetTime: "2099-01-01T00:00:00Z"},
			}},
		},
	}
}

func quotaManagerFor(t *testing.T, remaining float64) (cs *mcp.ClientSession, stateDir string) {
	t.Helper()
	mgr, dir := newTestManagerCfg(t, quotaFake(remaining), func(c *config.Config) {
		c.QuotaLow, c.QuotaCritical = 0.25, 0.05
	})
	return connect(t, mgr, nil), dir
}

func TestAgyUsageOverMCP(t *testing.T) {
	cs, _ := quotaManagerFor(t, 0.03)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_usage"})
	if err != nil || res.IsError {
		t.Fatalf("agy_usage: err=%v res=%+v", err, res)
	}
	groups, _ := structMap(t, res.StructuredContent)["groups"].([]any)
	if len(groups) != 2 {
		t.Fatalf("groups = %v", groups)
	}
	g := structMap(t, groups[0])
	if g["level"] != "critical" || g["remaining_percent"] != float64(3) || g["window"] != "5h" {
		t.Fatalf("gemini group = %v", g)
	}
	if got := structMap(t, groups[1])["level"]; got != "ok" {
		t.Fatalf("other group level = %v, want ok", got)
	}
	// An invalid max_age is a tool error, not a probe.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_usage", Arguments: map[string]any{"max_age": "soon"}})
	if err != nil || !res.IsError {
		t.Fatalf("invalid max_age: err=%v res=%+v, want a tool error", err, res)
	}
}

func TestRunResultsCarryQuota(t *testing.T) {
	cs, _ := quotaManagerFor(t, 0.5)
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: err=%v res=%+v", name, err, res)
		}
		return structMap(t, res.StructuredContent)
	}
	hasQuota := func(sc map[string]any) bool {
		q, ok := sc["quota"].(map[string]any)
		if !ok {
			return false
		}
		g, _ := q["groups"].([]any)
		return len(g) == 2
	}

	// Empty cache and background probing off (interval 0): quota is absent.
	first := call("agy_run_sync", map[string]any{"prompt": "x", "wait": "30s", "cwd": t.TempDir()})
	if _, present := first["quota"]; present {
		t.Fatalf("quota present without a snapshot: %v", first["quota"])
	}

	call("agy_usage", nil)
	sync := call("agy_run_sync", map[string]any{"prompt": "x", "wait": "30s", "cwd": t.TempDir()})
	if !hasQuota(sync) {
		t.Fatalf("agy_run_sync result lacks quota: %v", sync)
	}
	id, _ := sync["job_id"].(string)
	if !hasQuota(call("agy_status", map[string]any{"job_id": id})) {
		t.Fatal("agy_status result lacks quota")
	}
	if !hasQuota(call("agy_wait", map[string]any{"job_id": id, "wait": "30s"})) {
		t.Fatal("agy_wait result lacks quota")
	}
	run := call("agy_run", map[string]any{"prompt": "x", "cwd": t.TempDir()})
	if !hasQuota(run) {
		t.Fatal("agy_run result lacks quota")
	}
	// Let the async job finish before t.TempDir cleanup removes its directory.
	runID, _ := run["job_id"].(string)
	if st, _ := call("agy_wait", map[string]any{"job_id": runID, "wait": "30s"})["state"].(string); st != "done" {
		t.Fatalf("agy_run job state = %q after agy_wait, want done", st)
	}
}

func TestOptionalRunRefusedOverMCP(t *testing.T) {
	cs, stateDir := quotaManagerFor(t, 0.03)
	if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_usage"}); err != nil || res.IsError {
		t.Fatalf("agy_usage: err=%v res=%+v", err, res)
	}
	args := map[string]any{"prompt": "review", "model": geminiTestModel, "priority": "optional", "wait": "30s", "cwd": t.TempDir()}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_run_sync", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("optional run was not refused: %+v", res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{"Gemini Models", "critical", "3%", "2099-01-01T00:00:00Z"} {
		if !strings.Contains(text, want) {
			t.Errorf("refusal %q lacks %q", text, want)
		}
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 0 {
		t.Fatalf("state dir holds %d entries after a refusal, want none", len(entries))
	}

	args["priority"] = "normal"
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_run_sync", Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("normal run: err=%v res=%+v", err, res)
	}
	if id, _ := structMap(t, res.StructuredContent)["job_id"].(string); id == "" {
		t.Fatal("normal run returned no job id")
	}
}

func TestOptionalRunUnmappedModelRuns(t *testing.T) {
	cs, stateDir := quotaManagerFor(t, 0.03)
	if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_usage"}); err != nil || res.IsError {
		t.Fatalf("agy_usage: err=%v res=%+v", err, res)
	}

	// An optional run on an unknown or unpinned model is refused/deferred clearly
	// without claiming quota is exhausted, and leaves no job in stateDir.
	for _, tc := range []struct {
		args       map[string]any
		wantSubstr string
	}{
		{map[string]any{"prompt": "x", "model": "unknown-model-x", "priority": "optional", "wait": "30s", "cwd": t.TempDir()}, "unknown"},
		{map[string]any{"prompt": "x", "model": "claude-x", "priority": "optional", "wait": "30s", "cwd": t.TempDir()}, "unknown"},
		{map[string]any{"prompt": "x", "priority": "optional", "wait": "30s", "cwd": t.TempDir()}, "unpinned"},
	} {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_run_sync", Arguments: tc.args})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Fatalf("optional run with args %v was not refused: %+v", tc.args, res)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(text, tc.wantSubstr) {
			t.Errorf("refusal %q lacks %q", text, tc.wantSubstr)
		}
		for _, forbidden := range []string{"exhausted", "critical", "low"} {
			if strings.Contains(text, forbidden) {
				t.Errorf("refusal %q must not claim quota is %q", text, forbidden)
			}
		}
	}
	if entries, _ := os.ReadDir(stateDir); len(entries) != 0 {
		t.Fatalf("state dir holds %d entries after unknown/unpinned optional refusals, want none", len(entries))
	}

	// A mapped non-Gemini model in an OK group ("Claude and GPT Models" at 100%)
	// is allowed under priority optional.
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_run_sync",
		Arguments: map[string]any{"prompt": "x", "model": "claude-sonnet-5-5-low", "priority": "optional", "wait": "30s", "cwd": t.TempDir()}})
	if err != nil || res.IsError {
		t.Fatalf("optional run on mapped OK Claude model: err=%v res=%+v", err, res)
	}

	// Normal priority on an unknown model retains documented behavior and runs.
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "agy_run_sync",
		Arguments: map[string]any{"prompt": "x", "model": "unknown-model-x", "priority": "normal", "wait": "30s", "cwd": t.TempDir()}})
	if err != nil || res.IsError {
		t.Fatalf("normal run on unknown model: err=%v res=%+v", err, res)
	}
}
