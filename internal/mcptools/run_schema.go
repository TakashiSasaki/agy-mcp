package mcptools

import (
	"encoding/json"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

// Keep review limitations on each start tool: clients may abbreviate server
// instructions and omit individual property descriptions.
const reviewEvidenceGuide = `

Review evidence: distinguish a conceptual review of supplied assumptions from a repository review. For repository work, name exact files and a revision/diff, and require inspected files, commands run, evidence and unverified claims; cwd and git_head identify context, not proof of inspection. Separate confirmed defects, conditional risks and proposals; empty findings do not prove correctness. For standards/API claims, require specification version, primary source and implementation support, and independently verify proposed syntax and counterexamples. Findings are agent-reported, not server-attested inspection; done or partial false does not verify coverage or correctness. requested_model and selected_model are request/pre-execution metadata; effective_model null means the backend model is unverified.`

// Some clients render argument types without property descriptions. Keep the
// execution boundary and a compact input reference on each start tool too.
const runArgumentGuide = `

Execution boundary: cwd and all file paths belong to the server host. Inspect agy_info for hostname, default_cwd, versions, default_model and max_inline_wait. New work requires an existing cwd directory or refuses with workspace_unavailable (job_started false); existing idempotent jobs still replay. cwd and dirs select workspaces, not filesystem confinement. sandbox (default false) only forwards agy's terminal flag; filesystem, network and read-only isolation are unverified. Permission checks are disabled; a no-edit prompt is not enforced read-only access.

Arguments: prompt (required, self-contained task); project (required registered cloud project ID or unique name); title (optional cloud display title); expected_git_branch / expected_git_head (optional exact branch or full 40/64-hex commit from agy_resolve_workspace head_full; mismatch refuses with workspace_mismatch, job_started false, part of idempotency identity, checked after replay); model / agent (omit for server/CLI default; gemini-4-hydrogen-medium is a good default; see list_models and list_agents(cwd)); effort (low, medium, high, xhigh, max); mode (accept-edits or auto; plan is rejected); priority (normal default, or optional to refuse/defer on low or unmapped quota when a trusted reading exists); timeout (positive Go duration, max 24h, default 30m per agy_info); dirs (extra read/write workspaces); project_rules (default true; false does not reliably block cwd/dirs rules/hooks); json_schema (JSON-encoded schema string or server file path, omit for free text, e.g. {"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}); artifact_dirs (server-side evidence dirs, not execution workspaces); task_label (optional recovery label, max 128 chars).

Start refusal codes: start_error_code preserves the native refusal reason if a connector rewrites error_code; inspect job_started and next_action before retrying.

Continuation and retries: conversation_id resumes a specific thread (cwd still selects execution directory); continue_latest (default false) resolves the latest cached thread for canonical cwd or starts fresh (unreadable cache refuses with conversation_cache_unavailable). Mutually exclusive; concurrent runs on the same conversation are refused across cwd values. workspace_lock defaults to auto (exclusive per Git worktree, unlocked outside Git; shared allows concurrent read-only runs; exclusive serializes non-Git cwd; conflicts refuse with workspace_busy, job_started false); concurrency cap is shared across sibling servers using the same state dir. idempotency_key is scoped to the shared retained job store across restarts and both run tools, not per cwd or caller: matching normalized inputs replay the existing job (wait, include_result, priority, workspace_lock and task_label excluded), changed inputs reject. Keys expire only when GC removes the job (default 24h TTL after completion).`

const inlineWaitGuide = `

wait is a positive Go duration such as 30s or 45s. Omitted or empty uses the effective inline ceiling (built-in 45s to stay safely below ~60s MCP client timeouts, configurable with AGY_MCP_SYNC_WAIT_CAP; see agy_info.max_inline_wait). Larger values clamp to that ceiling. The deadline bounds execution and, with wait_for_cloud true, cloud confirmation. Follow the same job_id with agy_wait or agy_status.`

// runInputSchema augments inferred descriptions with machine-readable choices
// and examples. Empty enum values preserve the existing "use the default"
// spelling. Only static defaults are materialized: cwd, model and timeout must
// remain unset until the manager restores any persisted idempotent request.
func runInputSchema[In any]() *jsonschema.Schema {
	schema := inferredSchema[In]()
	schema.Properties["effort"].Enum = []any{"", agyEffortLow, agyEffortMedium, agyEffortHigh, agyEffortXHigh, agyEffortMax}
	schema.Properties["mode"].Enum = []any{"", agyModeAcceptEdits, agyModeAuto}
	schema.Properties["priority"].Enum = []any{"", "normal", "optional"}
	schema.Properties["priority"].Default = json.RawMessage(`"normal"`)
	schema.Properties["workspace_lock"].Enum = []any{"", manager.WorkspaceLockAuto, manager.WorkspaceLockExclusive, manager.WorkspaceLockShared}
	schema.Properties["workspace_lock"].Default = json.RawMessage(`"auto"`)
	schema.Properties["sandbox"].Default = json.RawMessage(`false`)
	schema.Properties["continue_latest"].Default = json.RawMessage(`false`)
	schema.Properties["project_rules"].Default = json.RawMessage(`true`)
	examples := map[string]any{
		"project":             "01234567-89ab-4cde-8123-456789abcdef",
		"title":               "README setup review",
		"prompt":              "Review README.md setup instructions. Read the file and report inspected revision, file/line evidence, assumptions and checks not run; distinguish confirmed defects from proposals. Do not edit files or run mutating commands. Write findings directly without delegating to another agent.",
		"cwd":                 "/srv/project",
		"workspace_lock":      manager.WorkspaceLockAuto,
		"expected_git_branch": "main",
		"expected_git_head":   "0123456789abcdef0123456789abcdef01234567",
		"model":               "gemini-4-hydrogen-medium",
		"effort":              agyEffortMedium,
		"mode":                agyModeAcceptEdits,
		"agent":               "reviewer",
		"sandbox":             true,
		"dirs":                []string{"/srv/specifications"},
		"project_rules":       true,
		"conversation_id":     "previous-conversation-id",
		"continue_latest":     false,
		"timeout":             "20m",
		"json_schema":         `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`,
		"priority":            "optional",
		"idempotency_key":     "review-project-20261105-01",
		"task_label":          "README setup review",
		"artifact_dirs":       []string{"/srv/evidence/review-01"},
	}
	for name, example := range examples {
		schema.Properties[name].Examples = []any{example}
	}
	if wait := schema.Properties["wait"]; wait != nil {
		wait.Examples = []any{"30s", "45s"}
		schema.Properties["wait_for_cloud"].Default = json.RawMessage(`false`)
		schema.Properties["wait_for_cloud"].Examples = []any{false, true}
	}
	if include := schema.Properties["include_result"]; include != nil {
		include.Examples = []any{false, true}
	}
	return schema
}
