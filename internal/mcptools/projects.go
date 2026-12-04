package mcptools

import (
	"context"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/tphakala/agy-mcp/v2/internal/manager"
)

const (
	toolAgyCreateProject    = "agy_create_project"
	toolAgyListProjects     = "agy_list_projects"
	toolAgySelectProject    = "agy_select_project"
	toolAgyResolveWorkspace = "agy_resolve_workspace"
)

type createProjectInput struct {
	Root string `json:"root" jsonschema:"absolute path to one existing folder on the server; AGY derives a new project name from this folder"`
}

type listProjectsInput struct {
	Query      string `json:"query,omitempty" jsonschema:"optional query substring to filter projects by name, id, repository URL, or folder name"`
	SyncFilter string `json:"sync_filter,omitempty" jsonschema:"optional filter by cloud sync status: 'all' (default), 'cloud_only' (synchronized with Antigravity cloud / AgiHub), or 'local_only' (local-only or unregistered repositories)"`
	Compact    bool   `json:"compact,omitempty" jsonschema:"if true, returns compact project summaries (id, name, root, is_cloud_synced, sync_scope) omitting detailed linked worktrees"`
	Limit      int    `json:"limit,omitempty" jsonschema:"maximum number of projects to return; default 0 returns all matching projects"`
}

type compactProjectInfo struct {
	ID                 string   `json:"id" jsonschema:"project identifier"`
	Name               string   `json:"name" jsonschema:"human-readable project name"`
	Root               string   `json:"root" jsonschema:"root directory of the project container or repository"`
	Roots              []string `json:"roots,omitempty" jsonschema:"all registered roots associated with this project ID when multi-root"`
	RepositoryURL      string   `json:"repository_url,omitempty" jsonschema:"git remote fetch URL if configured"`
	DefaultBranch      string   `json:"default_branch,omitempty" jsonschema:"default or main branch name"`
	IsCloudSynced      bool     `json:"is_cloud_synced" jsonschema:"true if this project is registered and synchronized with Antigravity cloud / AgiHub"`
	SyncScope          string   `json:"sync_scope" jsonschema:"synchronization scope: 'cloud', 'local_only', 'cli_default', or 'unregistered'"`
	ConversationCount  int      `json:"conversation_count" jsonschema:"total number of conversation sessions recorded for this project"`
	LastActiveTime     string   `json:"last_active_time,omitempty" jsonschema:"RFC3339 timestamp of the most recent conversation turn or update in this project"`
	Preferred          bool     `json:"preferred,omitempty" jsonschema:"true when multiple project IDs share this root and this entry is the primary active registration"`
	DuplicateRootCount int      `json:"duplicate_root_count,omitempty" jsonschema:"number of distinct project IDs sharing this root when greater than 1"`
}

type listProjectsOutput struct {
	Projects        []manager.ProjectInfo `json:"projects,omitempty" jsonschema:"list of discovered projects, repositories, and linked worktrees; multi-root projects have one entry per root and may repeat a project ID"`
	CompactProjects []compactProjectInfo  `json:"compact_projects,omitempty" jsonschema:"compact project summaries deduplicated by project ID when compact is true"`
}

type resolveWorkspaceInput struct {
	Project string `json:"project" jsonschema:"project name, project id, repository URL, or directory path to resolve"`
	Branch  string `json:"branch,omitempty" jsonschema:"optional full Git branch name or worktree folder alias. Exact case-sensitive branch names take precedence; otherwise case-insensitive branch/folder matches must be unique. With an absolute project directory, this verifies that directory's branch or folder alias and never silently ignores a mismatch"`
}

type resolveWorkspaceOutput struct {
	HeadFull   string   `json:"head_full,omitempty" jsonschema:"full Git commit object ID for expected_git_head on agy_run; present only for a uniquely resolved committed Git workspace, absent when unavailable"`
	Resolved   bool     `json:"resolved" jsonschema:"true if a concrete workspace directory was unambiguously resolved"`
	Path       string   `json:"path,omitempty" jsonschema:"execution directory; present only when resolved is true and ambiguous is false; never use candidate descriptions as cwd"`
	Branch     string   `json:"branch,omitempty" jsonschema:"active git branch for the resolved directory"`
	Head       string   `json:"head,omitempty" jsonschema:"short commit SHA for the resolved directory"`
	Ambiguous  bool     `json:"ambiguous" jsonschema:"always present; true means selection is required, resolved is false and path/branch/head are absent. false with resolved false means no matching selection or a missing/unavailable directory"`
	Candidates []string `json:"candidates,omitempty" jsonschema:"candidate workspace paths or branch descriptions when ambiguous"`
	Error      string   `json:"error,omitempty" jsonschema:"error explanation if resolution failed"`
}

func registerProjects(s *toolServer, mgr *manager.Manager) {
	addTool(s, &mcp.Tool{
		Name:        toolAgySelectProject,
		Title:       "Choose a cloud project",
		Annotations: annReadLocal,
		Description: "Use when the job's cloud project is unclear. Ask the user to pick from registered cloud projects in a form when the client supports it. If the result contains candidates, show their labels and wait for the user's choice. Pass the selected ID as project to agy_run or agy_run_sync. If the user declines or cancels, stop. This tool only selects the cloud destination. Use agy_resolve_workspace separately if the execution directory is unclear. Use agy_list_projects for project and worktree details.",
	}, func(_ context.Context, req *mcp.CallToolRequest, in selectProjectInput) (*mcp.CallToolResult, selectProjectOutput, error) {
		return selectCloudProject(mgr, req, in)
	})

	addTool(s, &mcp.Tool{
		Name:        toolAgyListProjects,
		Title:       "List registered projects",
		Annotations: annReadLocal,
		Description: "List registered Antigravity projects and repositories under /data with their paths, git remote URLs, default branches, active linked worktrees, and cloud synchronization status (is_cloud_synced, sync_scope, conversation_count, last_active_time). Every local resource is retained; project IDs can repeat across roots, and distinct registrations sharing a root remain discoverable. When multiple project IDs share a root, they are ordered with the most active registration first (highest conversation_count, newest last_active_time, cloud-synced first) with duplicate_root_count and preferred: true on the primary registration. Ordinary repositories and shared-bare repositories both enumerate linked worktrees. Local file URIs are decoded; remote file authorities and nonlocal URIs are omitted. Use sync_filter ('cloud_only', 'local_only') to filter by AgiHub cloud synchronization status. Use query to filter by name, ID, or repo URL. Set compact to true for lightweight project summaries without detailed worktrees, deduplicated by ID. Set limit to bound the returned results. Pair with agy_resolve_workspace to resolve a project to a concrete working directory for agy_run.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listProjectsInput) (*mcp.CallToolResult, listProjectsOutput, error) {
		list := mgr.ListProjects
		if in.Compact {
			list = mgr.ListProjectSummaries
		}
		projs, err := list(in.Query, in.SyncFilter)
		if err != nil {
			return nil, listProjectsOutput{}, err
		}
		if projs == nil {
			projs = []manager.ProjectInfo{}
		}
		if in.Compact {
			seen := make(map[string]int)
			compact := make([]compactProjectInfo, 0, len(projs))
			for i := range projs {
				p := &projs[i]
				if idx, exists := seen[p.ID]; exists {
					if !slices.Contains(compact[idx].Roots, p.Root) {
						compact[idx].Roots = append(compact[idx].Roots, p.Root)
					}
					if p.Preferred {
						compact[idx].Preferred = true
					}
					if p.DuplicateRootCount > compact[idx].DuplicateRootCount {
						compact[idx].DuplicateRootCount = p.DuplicateRootCount
					}
					continue
				}
				seen[p.ID] = len(compact)
				compact = append(compact, compactProjectInfo{
					ID:                 p.ID,
					Name:               p.Name,
					Root:               p.Root,
					Roots:              []string{p.Root},
					RepositoryURL:      p.RepositoryURL,
					DefaultBranch:      p.DefaultBranch,
					IsCloudSynced:      p.IsCloudSynced,
					SyncScope:          p.SyncScope,
					ConversationCount:  p.ConversationCount,
					LastActiveTime:     p.LastActiveTime,
					Preferred:          p.Preferred,
					DuplicateRootCount: p.DuplicateRootCount,
				})
			}
			if in.Limit > 0 && len(compact) > in.Limit {
				compact = compact[:in.Limit]
			}
			return nil, listProjectsOutput{CompactProjects: compact}, nil
		}
		if in.Limit > 0 && len(projs) > in.Limit {
			projs = projs[:in.Limit]
		}
		return nil, listProjectsOutput{Projects: projs}, nil
	})

	addTool(s, &mcp.Tool{
		Name:        toolAgyResolveWorkspace,
		Title:       "Resolve project workspace",
		Annotations: annReadLocal,
		Description: "Resolve project (required name, ID, repository URL or server-side absolute directory) and optional branch to a unique cwd for agy_run or agy_run_sync. Only resolved true with ambiguous false carries a usable path. A resolved committed Git workspace includes head_full for agy_run expected_git_head; head retains its short display value. An unborn branch can resolve without either HEAD field. Multiple matches return resolved false, ambiguous true and candidates, with no path/branch/head; a default branch is never selected implicitly. Specify a full branch name or an absolute candidate path, then resolve again. Exact case-sensitive branch names outrank case-insensitive branch/folder aliases; aliases must be unique. For an absolute directory, branch is a constraint on that directory, not a request to switch branches. Missing branches or directories return resolved false and an error, without a fallback path. Resolve again if the selected worktree changes branch or HEAD during discovery. A project registered with multiple roots remains ambiguous by ID; select an absolute root directory. Call agy_list_projects to browse choices. This tool never starts work or changes a checkout.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in resolveWorkspaceInput) (*mcp.CallToolResult, resolveWorkspaceOutput, error) {
		res, err := mgr.ResolveWorkspace(in.Project, in.Branch)
		if err != nil {
			return nil, resolveWorkspaceOutput{}, err
		}
		return nil, resolveWorkspaceOutput{
			Resolved:   res.Resolved,
			Path:       res.Path,
			Branch:     res.Branch,
			Head:       res.Head,
			HeadFull:   res.HeadFull,
			Ambiguous:  res.Ambiguous,
			Candidates: res.Candidates,
			Error:      res.Error,
		}, nil
	})

	addTool(s, &mcp.Tool{
		Name:  toolAgyCreateProject,
		Title: "Register an Antigravity project",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false), IdempotentHint: true, OpenWorldHint: new(true),
		},
		Description: "Register an existing server-side folder as a project with a write-protected AGY 1.5.4 or newer installation on Linux, without starting an agent turn. AGY names a new project after the folder. A unique existing eligible registration for that exact folder is returned instead of duplicating it. Multiple or ineligible registrations are refused; inspect agy_list_projects. Pass the returned project_id to agy_run and choose its cwd separately. This operation verifies the local project registration. Conversation sync is reported by the job tools.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in createProjectInput) (*mcp.CallToolResult, manager.ProjectCreation, error) {
		created, err := mgr.CreateProject(ctx, in.Root)
		return nil, created, err
	})
}
