package mcptools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/config"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

func TestProjectsToolsOverMCP(t *testing.T) {
	tempBase := filepath.Join(os.TempDir(), "agy-test-mcp-projects")
	if err := os.MkdirAll(tempBase, 0o755); err != nil {
		t.Fatalf("mkdir tempBase: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tempBase) })

	testProjectsDir := filepath.Join(tempBase, "projects")
	testDataDir := filepath.Join(tempBase, "data")
	_ = os.MkdirAll(testProjectsDir, 0o755)
	_ = os.MkdirAll(testDataDir, 0o755)

	sampleProjectDir := filepath.Join(tempBase, "sample-repo")
	_ = os.MkdirAll(sampleProjectDir, 0o755)

	projConfig := map[string]any{
		"id":   "sample-app",
		"name": "Sample App",
		"projectResources": map[string]any{
			"resources": []map[string]any{
				{
					"folderUri": sampleProjectDir,
					"gitFolder": map[string]any{
						"folderUri":     sampleProjectDir,
						"defaultBranch": "main",
					},
				},
			},
		},
	}
	b, err := json.Marshal(projConfig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	_ = os.WriteFile(filepath.Join(testProjectsDir, "sample.json"), b, 0o644)

	mgr := manager.New(config.Config{StateDir: t.TempDir()})
	mgr.SetProjectDirsForTest(testProjectsDir, testDataDir)

	cs := connect(t, mgr, nil)

	// 1. Call agy_list_projects
	resList, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyListProjects,
		Arguments: map[string]any{
			"query": "Sample",
		},
	})
	if err != nil || resList.IsError {
		t.Fatalf("call agy_list_projects: err=%v, res=%+v", err, resList)
	}
	scList := structMap(t, resList.StructuredContent)
	projs, ok := scList["projects"].([]any)
	if !ok || len(projs) != 1 {
		t.Fatalf("expected 1 project, got %#v", scList["projects"])
	}
	p0 := projs[0].(map[string]any)
	if p0["name"] != "Sample App" {
		t.Errorf("expected Sample App, got %v", p0["name"])
	}

	// 2. Call agy_resolve_workspace
	resResolve, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyResolveWorkspace,
		Arguments: map[string]any{
			"project": "sample-app",
		},
	})
	if err != nil || resResolve.IsError {
		t.Fatalf("call agy_resolve_workspace: err=%v, res=%+v", err, resResolve)
	}
	scResolve := structMap(t, resResolve.StructuredContent)
	if scResolve["resolved"] != true {
		t.Errorf("expected resolved=true, got %#v", scResolve)
	}
	if scResolve["path"] != sampleProjectDir {
		t.Errorf("expected path=%s, got %v", sampleProjectDir, scResolve["path"])
	}
	if scResolve["ambiguous"] != false {
		t.Errorf("unique resolution must return explicit ambiguous=false: %+v", scResolve)
	}
	resMissing, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyResolveWorkspace, Arguments: map[string]any{
		"project": "sample-app", "branch": "missing",
	}})
	if err != nil || resMissing.IsError {
		t.Fatalf("missing branch query: %+v, %v", resMissing, err)
	}
	out := structuredMap(t, resMissing)
	if out["resolved"] != false || out["ambiguous"] != false || out["path"] != nil || out["branch"] != nil || out["head"] != nil || out["error"] == nil {
		t.Fatalf("missing branch gave an unsafe fallback: %+v", out)
	}

	// 3. Call agy_list_projects with compact=true and limit=1
	resCompact, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: toolAgyListProjects,
		Arguments: map[string]any{
			"compact": true,
			"limit":   1,
		},
	})
	if err != nil || resCompact.IsError {
		t.Fatalf("call agy_list_projects compact: err=%v, res=%+v", err, resCompact)
	}
	scCompact := structMap(t, resCompact.StructuredContent)
	compactProjs, ok := scCompact["compact_projects"].([]any)
	if !ok || len(compactProjs) != 1 {
		t.Fatalf("expected 1 compact project, got %#v", scCompact["compact_projects"])
	}
	cp0 := compactProjs[0].(map[string]any)
	if cp0["id"] != "sample-app" || cp0["name"] != "Sample App" {
		t.Errorf("unexpected compact project: %#v", cp0)
	}
}

// Mutation guards: exact project IDs must consider all matches and the MCP
// projection must retain ambiguity while withholding execution metadata.
func TestProjectsAmbiguityOverMCP(t *testing.T) {
	projects := t.TempDir()
	for _, name := range []string{"one", "two"} {
		root := t.TempDir()
		configJSON, err := json.Marshal(map[string]any{
			"id": "duplicate", "name": name,
			"projectResources": map[string]any{"resources": []any{map[string]any{"folderUri": root}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projects, name+".json"), configJSON, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mgr := manager.New(config.Config{StateDir: t.TempDir()})
	mgr.SetProjectDirsForTest(projects, t.TempDir())
	res, err := connect(t, mgr, nil).CallTool(t.Context(), &mcp.CallToolParams{Name: toolAgyResolveWorkspace, Arguments: map[string]any{"project": "duplicate"}})
	if err != nil || res.IsError {
		t.Fatalf("ambiguous query: %+v, %v", res, err)
	}
	out := structuredMap(t, res)
	candidates, ok := out["candidates"].([]any)
	if !ok || len(candidates) != 2 || out["resolved"] != false || out["ambiguous"] != true || out["path"] != nil || out["branch"] != nil || out["head"] != nil {
		t.Fatalf("ambiguous response exposed an execution target: %+v", out)
	}
}
