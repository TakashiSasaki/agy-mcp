package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// ProjectWorktree models a linked worktree or checkout associated with a project.
type ProjectWorktree struct {
	HeadFull string `json:"head_full,omitempty" jsonschema:"full Git commit object ID for expected_git_head preconditions; absent if unavailable"`
	Path     string `json:"path" jsonschema:"absolute path to the active linked worktree directory"`
	Branch   string `json:"branch,omitempty" jsonschema:"active git branch name for this worktree"`
	Head     string `json:"head,omitempty" jsonschema:"short commit SHA of the current HEAD"`
	IsClean  bool   `json:"is_clean" jsonschema:"true if Git reports no tracked changes; untracked files are ignored"`
}

const defaultCLIProjectID = "default-cli-project"

// ProjectInfo provides structured metadata for a repository/project.
type ProjectInfo struct {
	ID                 string            `json:"id" jsonschema:"project identifier; a multi-root project has one entry per root with the same identifier"`
	Name               string            `json:"name" jsonschema:"human-readable project name"`
	Root               string            `json:"root" jsonschema:"root directory of the project container or repository"`
	RepositoryURL      string            `json:"repository_url,omitempty" jsonschema:"git remote fetch URL if configured"`
	DefaultBranch      string            `json:"default_branch,omitempty" jsonschema:"default or main branch name"`
	Worktrees          []ProjectWorktree `json:"worktrees" jsonschema:"list of active linked worktrees and working branches"`
	IsCloudSynced      bool              `json:"is_cloud_synced" jsonschema:"true if this project is registered and synchronized with Antigravity cloud / AgiHub"`
	SyncScope          string            `json:"sync_scope" jsonschema:"synchronization scope: 'cloud' (registered cloud project), 'local_only' (isWorkspaceOnly set to true), 'cli_default' (default CLI scope), or 'unregistered' (directory under /data not registered in Antigravity)"`
	ConversationCount  int               `json:"conversation_count" jsonschema:"total number of conversation sessions recorded for this project in conversation_summaries.db"`
	LastActiveTime     string            `json:"last_active_time,omitempty" jsonschema:"RFC3339 timestamp of the most recent conversation turn or update in this project"`
	Preferred          bool              `json:"preferred,omitempty" jsonschema:"true when multiple project IDs share this root and this entry is the primary active registration (highest conversation_count, newest last_active_time, cloud-synced first)"`
	DuplicateRootCount int               `json:"duplicate_root_count,omitempty" jsonschema:"number of distinct project IDs sharing this root when greater than 1; absent when the root has a single registration"`
}

// MatchesQuery applies the same substring filter to each resource of a project.
func (p *ProjectInfo) MatchesQuery(query string) bool {
	q := strings.ToLower(query)
	return strings.Contains(strings.ToLower(p.Name), q) ||
		strings.Contains(strings.ToLower(p.ID), q) ||
		strings.Contains(strings.ToLower(p.RepositoryURL), q) ||
		strings.Contains(strings.ToLower(filepath.Base(p.Root)), q)
}

// ResolveWorkspaceResult carries a path only for a unique selection. Resolved
// and Ambiguous are mutually exclusive; candidates never authorize execution.
type ResolveWorkspaceResult struct {
	HeadFull   string   `json:"head_full,omitempty"`
	Resolved   bool     `json:"resolved"`
	Path       string   `json:"path,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Head       string   `json:"head,omitempty"`
	Ambiguous  bool     `json:"ambiguous"`
	Candidates []string `json:"candidates,omitempty"`
	Error      string   `json:"error,omitempty"`
}

func defaultProjectsConfigDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "config", "projects")
}

// ListProjects discovers registered Antigravity projects from ~/.gemini/config/projects/*.json
// and canonical repositories under /data. Optional syncFilter ("cloud_only", "local_only", "all")
// filters projects by their cloud synchronization status.
func (m *Manager) ListProjects(query string, syncFilter ...string) ([]ProjectInfo, error) {
	return m.listProjects(query, projectGitFull, syncFilter...)
}

// ListProjectSummaries provides metadata for compact lists and selectors.
func (m *Manager) ListProjectSummaries(query string, syncFilter ...string) ([]ProjectInfo, error) {
	return m.listProjects(query, projectGitSummary, syncFilter...)
}

type projectGitDetail uint8

const (
	projectGitNone projectGitDetail = iota
	projectGitSummary
	projectGitFull
)

func (m *Manager) listProjects(query string, gitDetail projectGitDetail, syncFilter ...string) ([]ProjectInfo, error) {
	projDir := m.projectsDir
	if projDir == "" {
		projDir = defaultProjectsConfigDir()
	}
	dataDir := m.dataDir
	if dataDir == "" {
		dataDir = "/data"
	}

	projects, registeredRoots, _ := discoverRegisteredProjects(projDir)
	discoverDataProjects(dataDir, projects, registeredRoots)

	// Fetch conversation counts and last active times from SQLite DB if available
	stats, _ := m.GetProjectConversationStats()

	var filter string
	if len(syncFilter) > 0 {
		filter = strings.ToLower(syncFilter[0])
	}

	var out []ProjectInfo
	for _, proj := range projects {
		if (filter == "cloud_only" && !proj.IsCloudSynced) || (filter == "local_only" && proj.IsCloudSynced) {
			continue
		}

		if gitDetail != projectGitNone && !populateProjectGit(proj, query, gitDetail == projectGitFull) {
			continue
		}
		if s, ok := stats[proj.ID]; ok {
			proj.ConversationCount = s.Count
			proj.LastActiveTime = s.LastActive
		}
		out = append(out, *proj)
	}

	annotateAndSortProjects(out)

	if out == nil {
		out = []ProjectInfo{}
	}
	return out, nil
}

// compareProjectActivity orders two project registrations sharing a root (or
// competing for prominence) with active, higher-conversation-count,
// newer-last-active, cloud-synced entries first, falling back to deterministic
// name and ID order.
func compareProjectActivity(a, b ProjectInfo) int {
	if a.ConversationCount != b.ConversationCount {
		if a.ConversationCount > b.ConversationCount {
			return -1
		}
		return 1
	}
	if cmp := compareProjectLastActiveDesc(a.LastActiveTime, b.LastActiveTime); cmp != 0 {
		return cmp
	}
	if a.IsCloudSynced != b.IsCloudSynced {
		if a.IsCloudSynced {
			return -1
		}
		return 1
	}
	if cmp := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); cmp != 0 {
		return cmp
	}
	if cmp := strings.Compare(a.ID, b.ID); cmp != 0 {
		return cmp
	}
	return strings.Compare(a.Name, b.Name)
}

// CompareProjectLastActiveDesc orders two RFC3339/RFC3339Nano timestamps
// newest-first, treating empty timestamps as older than any valid timestamp.
func CompareProjectLastActiveDesc(a, b string) int {
	return compareProjectLastActiveDesc(a, b)
}

func compareProjectLastActiveDesc(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return 1
	}
	if b == "" {
		return -1
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		if cmp := tb.Compare(ta); cmp != 0 {
			return cmp
		}
	}
	if a > b {
		return -1
	}
	return 1
}

// annotateAndSortProjects marks duplicate-root groups with DuplicateRootCount
// and Preferred on the primary active registration, then sorts projects
// deterministically so entries sharing a root appear together with the active
// registration first.
func annotateAndSortProjects(out []ProjectInfo) {
	if len(out) == 0 {
		return
	}
	rootIDs := make(map[string]map[string]struct{}, len(out))
	bestByRoot := make(map[string]ProjectInfo, len(out))
	for i := range out {
		p := out[i]
		if rootIDs[p.Root] == nil {
			rootIDs[p.Root] = make(map[string]struct{})
		}
		rootIDs[p.Root][p.ID] = struct{}{}
		if cur, ok := bestByRoot[p.Root]; !ok || compareProjectActivity(p, cur) < 0 {
			bestByRoot[p.Root] = p
		}
	}
	for i := range out {
		p := &out[i]
		count := len(rootIDs[p.Root])
		if count > 1 {
			p.DuplicateRootCount = count
			p.Preferred = p.ID == bestByRoot[p.Root].ID
		} else {
			p.DuplicateRootCount = 0
			p.Preferred = false
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		bestA, bestB := bestByRoot[a.Root], bestByRoot[b.Root]
		lowerA, lowerB := strings.ToLower(bestA.Name), strings.ToLower(bestB.Name)
		if lowerA != lowerB {
			return lowerA < lowerB
		}
		if a.Root != b.Root {
			if cmp := compareProjectActivity(bestA, bestB); cmp != 0 {
				return cmp < 0
			}
			return a.Root < b.Root
		}
		return compareProjectActivity(a, b) < 0
	})
}

type projectKey struct{ id, name, root string }

type projectRegistration struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	IsWorkspaceOnly  *bool  `json:"isWorkspaceOnly,omitempty"`
	ProjectResources struct {
		Resources []struct {
			FolderURI string `json:"folderUri"`
			GitFolder struct {
				FolderURI     string `json:"folderUri"`
				DefaultBranch string `json:"defaultBranch"`
			} `json:"gitFolder"`
		} `json:"resources"`
	} `json:"projectResources"`
}

// Discovery can show readable entries when another registration is damaged.
// Creation requires a complete scan so it does not duplicate an unseen entry.
func discoverRegisteredProjects(dir string) (projects map[projectKey]*ProjectInfo, roots map[string]bool, incomplete error) {
	projects = make(map[projectKey]*ProjectInfo)
	roots = make(map[string]bool)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		return projects, roots, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			incomplete = fmt.Errorf("read project registration %s: %w", entry.Name(), err)
			continue
		}
		var registration projectRegistration
		if err := json.Unmarshal(data, &registration); err != nil {
			incomplete = fmt.Errorf("decode project registration %s: %w", entry.Name(), err)
			continue
		}
		if registration.ID == "" {
			incomplete = fmt.Errorf("project registration %s has no ID", entry.Name())
			if registration.Name == "" {
				continue
			}
		}
		for _, resource := range registration.ProjectResources.Resources {
			uri := resource.GitFolder.FolderURI
			if uri == "" {
				uri = resource.FolderURI
			}
			root, ok := projectResourcePath(uri)
			if !ok {
				continue
			}
			id, name := registration.ID, registration.Name
			if id == "" {
				id = filepath.Base(root)
			}
			if name == "" {
				name = filepath.Base(root)
			}
			syncScope := "cloud"
			isCloudSynced := true
			switch {
			case id == defaultCLIProjectID:
				syncScope = "cli_default"
				isCloudSynced = false
			case id == "outside-of-project":
				syncScope = "outside_project"
				isCloudSynced = false
			case registration.IsWorkspaceOnly != nil && *registration.IsWorkspaceOnly:
				syncScope = "local_only"
				isCloudSynced = false
			}

			// Keep each resource and registration identity for ambiguity checks.
			key := projectKey{id, name, root}
			projects[key] = &ProjectInfo{
				ID:            id,
				Name:          name,
				Root:          root,
				DefaultBranch: resource.GitFolder.DefaultBranch,
				IsCloudSynced: isCloudSynced,
				SyncScope:     syncScope,
			}
			roots[root] = true
		}
	}
	return projects, roots, incomplete
}

func discoverDataProjects(dir string, projects map[projectKey]*ProjectInfo, registeredRoots map[string]bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		root := filepath.Join(dir, entry.Name())
		if registeredRoots[root] || projectGitDir(root) == "" {
			continue
		}
		name := entry.Name()
		projects[projectKey{name, name, root}] = &ProjectInfo{
			ID:            name,
			Name:          name,
			Root:          root,
			IsCloudSynced: false,
			SyncScope:     "unregistered",
		}
	}
}

func projectGitDir(root string) string {
	bareDir := filepath.Join(root, ".bare")
	if info, err := os.Stat(bareDir); err == nil && info.IsDir() {
		return bareDir
	}
	gitDir := filepath.Join(root, ".git")
	if _, err := os.Stat(gitDir); err == nil {
		return gitDir
	}
	return ""
}

// projectResourcePath accepts absolute local paths and local file URIs only.
// URL.Path decodes percent escapes once, preserving literal percent sequences.
func projectResourcePath(resource string) (string, bool) {
	path := resource
	if strings.HasPrefix(strings.ToLower(resource), "file:") {
		u, err := url.Parse(resource)
		if err != nil || u.Opaque != "" || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return "", false
		}
		path = filepath.FromSlash(u.Path)
		// A Windows file URI uses /C:/..., while native paths use C:\\... .
		if len(path) > 1 && os.IsPathSeparator(path[0]) && filepath.VolumeName(path[1:]) != "" {
			path = path[1:]
		}
	}
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", false
	}
	return filepath.Clean(path), true
}

// populateProjectGit checks the remote before matching because the query can
// match a repository URL. Matching rows use worktree branches to infer a
// default branch. Only full listings also read worktree change status.
func populateProjectGit(project *ProjectInfo, query string, includeWorktrees bool) bool {
	targetGitDir := projectGitDir(project.Root)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if targetGitDir != "" {
		if remoteURL := projectGitRemote(ctx, targetGitDir); remoteURL != "" {
			project.RepositoryURL = remoteURL
		}
	}
	if query != "" && !project.MatchesQuery(query) {
		return false
	}

	if includeWorktrees {
		project.Worktrees = []ProjectWorktree{}
	}
	if targetGitDir == "" || (!includeWorktrees && project.DefaultBranch != "") {
		return true
	}
	worktrees := inspectProjectWorktrees(ctx, targetGitDir)
	if len(worktrees) == 0 {
		return true
	}
	if project.DefaultBranch == "" {
		project.DefaultBranch = worktrees[0].Branch
		for _, wt := range worktrees {
			if wt.Branch == "main" || wt.Branch == "master" {
				project.DefaultBranch = wt.Branch
				break
			}
		}
	}
	if includeWorktrees {
		for i := range worktrees {
			worktree := &worktrees[i]
			if worktree.HeadFull == "" {
				continue
			}
			statusCtx, stop := context.WithTimeout(context.Background(), time.Second)
			dirty := gitDirty(statusCtx, worktree.Path)
			stop()
			worktree.IsClean = dirty != nil && !*dirty
		}
		project.Worktrees = worktrees
	}
	return true
}

func projectGitRemote(ctx context.Context, gitDir string) string {
	cmd := probeCmd(ctx, "git", "--git-dir="+gitDir, "remote", "-v")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	remotes := parseGitRemotes(string(out))
	if u, ok := remotes["github"]; ok {
		return u
	}
	if u, ok := remotes["origin"]; ok {
		return u
	}
	for _, u := range remotes {
		return u
	}
	return ""
}

func inspectProjectWorktrees(ctx context.Context, gitDir string) []ProjectWorktree {
	// Both ordinary and shared-bare repositories can own linked worktrees.
	cmd := probeCmd(ctx, "git", "--git-dir="+gitDir, "worktree", "list", "--porcelain", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseWorktreeList(string(out), gitDir)
}

func parseGitRemotes(output string) map[string]string {
	remotes := make(map[string]string)
	for line := range strings.Lines(output) {
		parts := strings.Fields(line)
		if len(parts) >= 3 && parts[2] == "(fetch)" {
			remotes[parts[0]] = parts[1]
		}
	}
	return remotes
}

func parseWorktreeList(output, bareDir string) []ProjectWorktree {
	var worktrees []ProjectWorktree
	var curPath, curHead, curBranch string
	var isBare bool

	flush := func() {
		if curPath != "" && !isBare && curPath != bareDir {
			cleanPath := filepath.Clean(curPath)
			if fi, err := os.Stat(cleanPath); err == nil && fi.IsDir() {
				var head, fullHead string
				if validExpectedGitHead(curHead) && strings.Trim(curHead, "0") != "" {
					head, fullHead = curHead[:7], curHead
				}
				branch := strings.TrimPrefix(curBranch, "refs/heads/")
				worktrees = append(worktrees, ProjectWorktree{
					Path:     cleanPath,
					HeadFull: fullHead,
					Branch:   branch,
					Head:     head,
				})
			}
		}
		curPath, curHead, curBranch = "", "", ""
		isBare = false
	}

	for line := range strings.SplitSeq(output, "\x00") {
		if line == "" {
			flush()
			continue
		}
		if line == "bare" {
			isBare = true
			continue
		}
		field, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch field {
		case "worktree":
			curPath = value
		case "HEAD":
			curHead = value
		case "branch":
			curBranch = value
		}
	}
	flush()
	return worktrees
}

// ResolveWorkspace selects a unique working directory without guessing a
// default when multiple worktrees match. An explicit directory pins the path;
// an accompanying branch must match that directory's branch or folder alias.
func (m *Manager) ResolveWorkspace(projectQuery, branchQuery string) (ResolveWorkspaceResult, error) {
	if projectQuery == "" {
		return ResolveWorkspaceResult{Resolved: false, Error: "project query is required"}, nil
	}

	// 1. Direct path check
	cleanPath := filepath.Clean(projectQuery)
	if filepath.IsAbs(cleanPath) {
		return resolveWorkspaceDirectory(cleanPath, branchQuery), nil
	}

	// 2. List projects and match
	projects, err := m.ListProjects("")
	if err != nil {
		return ResolveWorkspaceResult{}, err
	}

	var matched []ProjectInfo
	pq := strings.ToLower(projectQuery)

	// Strategy A: Exact ID match
	for i := range projects {
		p := &projects[i]
		if strings.EqualFold(p.ID, projectQuery) {
			matched = append(matched, *p)
		}
	}
	// Strategy B: Exact Name match
	if len(matched) == 0 {
		for i := range projects {
			p := &projects[i]
			if strings.EqualFold(p.Name, projectQuery) {
				matched = append(matched, *p)
			}
		}
	}
	// Strategy C: Exact Base folder match
	if len(matched) == 0 {
		for i := range projects {
			p := &projects[i]
			if strings.EqualFold(filepath.Base(p.Root), projectQuery) {
				matched = append(matched, *p)
			}
		}
	}
	// Strategy D: Substring match
	if len(matched) == 0 {
		for i := range projects {
			p := &projects[i]
			if strings.Contains(strings.ToLower(p.Name), pq) || strings.Contains(strings.ToLower(p.RepositoryURL), pq) {
				matched = append(matched, *p)
			}
		}
	}

	if len(matched) == 0 {
		return ResolveWorkspaceResult{
			Resolved: false,
			Error:    fmt.Sprintf("no project found matching %q", projectQuery),
		}, nil
	}

	if len(matched) > 1 {
		if chosen, ok := chooseSingleRootMatch(matched); ok {
			return resolveProjectWorktree(chosen, branchQuery), nil
		}
		var candNames []string
		for i := range matched {
			p := &matched[i]
			candNames = append(candNames, fmt.Sprintf("%s (%s, %s)", p.Name, p.Root, p.ID))
		}
		slices.Sort(candNames)
		return ResolveWorkspaceResult{
			Resolved:   false,
			Ambiguous:  true,
			Candidates: candNames,
			Error:      fmt.Sprintf("multiple projects matched %q, be more specific", projectQuery),
		}, nil
	}

	return resolveProjectWorktree(matched[0], branchQuery), nil
}

func canonicalProjectRoot(root string) string {
	clean := filepath.Clean(root)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	return clean
}

// chooseSingleRootMatch resolves duplicate registrations that share one
// canonical root directory deterministically using Preferred/activity order
// with ID tie-breaking. Different roots remain ambiguous.
func chooseSingleRootMatch(matched []ProjectInfo) (ProjectInfo, bool) {
	if len(matched) == 0 {
		return ProjectInfo{}, false
	}
	baseRoot := canonicalProjectRoot(matched[0].Root)
	best := matched[0]
	for i := 1; i < len(matched); i++ {
		if canonicalProjectRoot(matched[i].Root) != baseRoot {
			return ProjectInfo{}, false
		}
		cur := matched[i]
		if cur.Preferred != best.Preferred {
			if cur.Preferred {
				best = cur
			}
			continue
		}
		if compareProjectActivity(cur, best) < 0 {
			best = cur
		}
	}
	return best, true
}

func resolveWorkspaceDirectory(path, branchQuery string) ResolveWorkspaceResult {
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		return ResolveWorkspaceResult{Error: fmt.Sprintf("workspace directory %q does not exist or is unavailable", path)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// An unborn branch has a symbolic ref before it has a commit.
	branch, _ := readGitBranch(ctx, path)
	var head string
	if branchQuery != "" && !strings.EqualFold(branch, branchQuery) && !strings.EqualFold(filepath.Base(path), branchQuery) {
		return ResolveWorkspaceResult{Error: fmt.Sprintf("branch %q does not match directory %q (branch %q)", branchQuery, path, branch)}
	}
	fullHead, _ := readGitHead(ctx, path)
	if fullHead != "" {
		if out, err := probeCmd(ctx, "git", "-C", path, "rev-parse", "--short", fullHead).Output(); err == nil {
			head = strings.TrimSpace(string(out))
		}
	}
	return ResolveWorkspaceResult{Resolved: true, Path: path, Branch: branch, Head: head, HeadFull: fullHead}
}

func worktreeCandidates(worktrees []ProjectWorktree) []string {
	paths := make([]string, 0, len(worktrees))
	for _, wt := range worktrees {
		paths = append(paths, fmt.Sprintf("%s [%s]", wt.Path, wt.Branch))
	}
	slices.Sort(paths)
	return paths
}

func resolveProjectWorktree(proj ProjectInfo, branchQuery string) ResolveWorkspaceResult {
	if len(proj.Worktrees) == 0 && branchQuery == "" {
		return resolveWorkspaceDirectory(proj.Root, "")
	}
	matches := proj.Worktrees
	if branchQuery != "" {
		matches = nil
		// Full, case-sensitive Git branch names outrank convenience aliases.
		for _, wt := range proj.Worktrees {
			if wt.Branch == branchQuery {
				matches = append(matches, wt)
			}
		}
		if len(matches) == 0 {
			for _, wt := range proj.Worktrees {
				if strings.EqualFold(wt.Branch, branchQuery) || strings.EqualFold(filepath.Base(wt.Path), branchQuery) {
					matches = append(matches, wt)
				}
			}
		}
	}
	switch len(matches) {
	case 0:
		return ResolveWorkspaceResult{Candidates: worktreeCandidates(proj.Worktrees),
			Error: fmt.Sprintf("branch %q not found in project %q; choose an available branch or path", branchQuery, proj.Name)}
	case 1:
		wt := matches[0]
		out := resolveWorkspaceDirectory(wt.Path, "")
		if out.Resolved {
			if out.Branch != wt.Branch || out.HeadFull != wt.HeadFull {
				return ResolveWorkspaceResult{Error: fmt.Sprintf("workspace %q changed branch or HEAD during discovery; resolve it again", wt.Path)}
			}
			out.Head = wt.Head
		}
		return out
	default:
		return ResolveWorkspaceResult{Ambiguous: true, Candidates: worktreeCandidates(matches),
			Error: fmt.Sprintf("multiple worktrees match project %q and branch %q; specify an exact branch or absolute path", proj.Name, branchQuery)}
	}
}
