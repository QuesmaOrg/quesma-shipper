package sources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
)

const notrajectories = ".notrajectories"

// RepoFilter attributes candidates to the repository their session ran in and drops the
// ones whose repository carries a .notrajectories marker.
//
// Not a glob: only Claude Code encodes the working directory in the path; Codex files a
// rollout under its start date and the repository appears only in a cwd field inside the
// file. So attribution asks the file, with the catalog's own bounded head probe, and only
// for the sources that probe names.
type RepoFilter struct {
	probe *CWDProbe
	git   bool
	home  string

	// cwds caches a hit per project directory (every session under an agent-encoded
	// projects/<cwd> directory shares the answer) and hits and misses per file (a sidecar
	// with no cwd field must not speak for its siblings); scopes caches the git resolution
	// per cwd. Markers are deliberately not cached: a stat is cheap, and a marker created
	// while the daemon runs must bite on the next flush, not the next restart.
	cwds   map[string]string
	scopes map[string]gitScope

	// repos caches each repository by common git dir, so its worktrees read its config once.
	repos map[string]*formats.Repository

	// anchors names the sources whose files take their folders from an anchor file or encoded
	// project directory, and anchored caches those folders; see anchor.go.
	anchors  map[string]sessionAnchor
	anchored map[string][]string

	// sessionCWDs caches Claude session-id -> cwd lookups for file-history and todos artifacts.
	sessionCWDs map[string]string
}

// gitScope is the checkout containing a working directory, the repository's main checkout and
// its common git dir; all empty outside git, main alone empty for a bare repository.
type gitScope struct {
	root, main, common string
}

// CWDProbe is the bounded head-of-file probe: the sources whose files name their session's cwd,
// and the fields that hold it.
type CWDProbe struct {
	From   []string
	Fields []string
}

const cwdScanBytes = 64 << 10

// RepoFilter builds the attributor. Claude Code states cwd at the top level of a transcript
// record, Codex under payload, the Copilot CLI under data.context.
func (c *Compiled) RepoFilter() *RepoFilter {
	home, _ := os.UserHomeDir()
	f := newRepoFilter(
		&CWDProbe{From: []string{"claude-code-transcripts", "claude-code-context", "codex-rollouts", "codex-togetherlink-rollouts", "pi-sessions", "opencode-sessions", "opencode-tool-outputs", "hermes-sessions", "antigravity-sessions"}, Fields: []string{"cwd", "payload.cwd", "data.context.cwd"}},
		true,
		home)
	f.anchors = copilotAnchors(f.probe)
	for id, anchor := range cursorAnchors(home) {
		f.anchors[id] = anchor
	}
	return f
}

func newRepoFilter(probe *CWDProbe, git bool, home string) *RepoFilter {
	return &RepoFilter{probe: probe, git: git, home: home, cwds: map[string]string{}, scopes: map[string]gitScope{}, repos: map[string]*formats.Repository{}, anchored: map[string][]string{}, sessionCWDs: map[string]string{}}
}

// CWD is the working directory a candidate's session ran in, or "" when none was found,
// which is a legal outcome.
func (f *RepoFilter) CWD(src Resolved, c Candidate) string {
	if f == nil {
		return ""
	}
	if a, ok := f.anchors[src.ID]; ok {
		// A multi-root workspace has no single working directory.
		if dirs := f.anchoredDirs(src, c, a); len(dirs) == 1 {
			return dirs[0]
		}
		return ""
	}
	if f.probe == nil || !slices.Contains(f.probe.From, src.ID) {
		return ""
	}
	if c.CWD != "" {
		return cleanCWD(c.CWD)
	}
	// Spill content and Antigravity transcripts take workspace attribution only from their session store.
	if src.ID == "opencode-tool-outputs" || src.ID == "antigravity-sessions" {
		return ""
	}
	if src.ID == "claude-code-context" {
		if sid := claudeSessionIDFromRel(c.RelPath); sid != "" {
			return f.claudeSessionCWD(src.Root, sid)
		}
	}
	key := c.Path
	projDir := projectDirOf(c.RelPath)
	if projDir != "" {
		key = src.Root + "\x00" + projDir
		if cwd, hit := f.cwds[key]; hit {
			return cwd
		}
	}
	if cwd, hit := f.cwds[c.Path]; hit {
		return cwd
	}
	cwd := ""
	if p, ok := probeCWD(c.Path, f.probe); ok {
		cwd = cleanCWD(p)
	} else if projDir != "" {
		// Sidecars and memory files can sort before any session JSONL; probe sibling transcripts.
		cwd = f.probeProjectDirCWD(filepath.Join(src.Root, "projects", projDir))
	}
	if cwd != "" {
		f.cwds[key] = cwd
	}
	f.cwds[c.Path] = cwd
	return cwd
}

func cleanCWD(cwd string) string {
	p := filepath.Clean(strings.TrimSpace(filepath.FromSlash(cwd)))
	if p == "." || p == string(filepath.Separator) {
		return ""
	}
	return p
}

// RepoName is the last path segment, matched exactly: "acme" must never also mean
// "client-acme", because over-ignoring is silent.
func RepoName(cwd string) string {
	if cwd == "" {
		return ""
	}
	return filepath.Base(cwd)
}

// Marker is the .notrajectories governing dir: the nearest up to the checkout root (home
// outside git), else the main checkout's. A marker above a repository never counts.
func (f *RepoFilter) Marker(dir string) (string, bool) {
	if f == nil || dir == "" {
		return "", false
	}
	sc := f.scopeOf(dir)
	if p, ok := f.markerBetween(dir, sc.root); ok {
		return p, true
	}
	if sc.main != "" && sc.main != sc.root {
		return markerAt(sc.main)
	}
	return "", false
}

// markerBetween walks from dir up to stop inclusive; an empty stop means the walk runs to
// the home directory, and the filesystem root always ends it.
func (f *RepoFilter) markerBetween(dir, stop string) (string, bool) {
	for d := dir; ; d = filepath.Dir(d) {
		if p, ok := markerAt(d); ok {
			return p, true
		}
		if d == stop || d == f.home || filepath.Dir(d) == d {
			return "", false
		}
	}
}

func MarkerPath(dir string) string {
	return filepath.Join(dir, notrajectories)
}

func markerAt(dir string) (string, bool) {
	p := MarkerPath(dir)
	if _, err := os.Lstat(p); err != nil {
		return "", false
	}
	return p, true
}

// RepoDir is the directory that stands for a candidate's repository: the main working
// tree when the session ran inside a git checkout (so a worktree folds into its
// repository), the session's own working directory otherwise, "" when none was found.
func (f *RepoFilter) RepoDir(src Resolved, c Candidate) string {
	cwd := f.CWD(src, c)
	if main := f.scopeOf(cwd).main; main != "" {
		return main
	}
	return cwd
}

// A checkout at or above home (dotfiles) would claim every directory under it.
func (f *RepoFilter) scopeOf(cwd string) gitScope {
	if cwd == "" || !f.git {
		return gitScope{}
	}
	if sc, hit := f.scopes[cwd]; hit {
		return sc
	}
	sc := gitScope{}
	if root, common, ok := findGitDir(cwd, f.home); ok {
		sc = gitScope{root: root, main: mainWorktreeDir(common), common: common}
	}
	f.scopes[cwd] = sc
	return sc
}

// Repository is the git repository a candidate's session ran in, nil outside git or when no
// working directory was found.
func (f *RepoFilter) Repository(src Resolved, c Candidate) *formats.Repository {
	sc := f.scopeOf(f.CWD(src, c))
	if sc.common == "" {
		return nil
	}
	repo, hit := f.repos[sc.common]
	if !hit {
		// One repository, one git_dir: a worktree's .git file holds the resolved path, while a
		// checkout reached through a symlink keeps the link. A deleted repository fails here.
		if common, err := filepath.EvalSymlinks(sc.common); err == nil {
			repo = &formats.Repository{GitDir: common, MainWorktree: mainWorktreeDir(common), Remotes: gitRemotes(common)}
		}
		f.repos[sc.common] = repo
	}
	return repo
}

func (f *RepoFilter) Match(src Resolved, c Candidate) bool {
	if f == nil {
		return false
	}
	dirs := []string{f.CWD(src, c)}
	if a, ok := f.anchors[src.ID]; ok {
		dirs = f.anchoredDirs(src, c, a)
	}
	for _, dir := range dirs {
		if _, marked := f.Marker(dir); marked {
			return true
		}
	}
	return false
}

// Untrack drops a marker in dir; Track removes dir's own marker. Both are idempotent, and
// Track deliberately never removes an ancestor's marker: that one may govern other
// repositories too, so lifting it is a decision to make where the file is.
func (f *RepoFilter) Untrack(dir string) error {
	p := MarkerPath(dir)
	file, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err == nil {
		return file.Close()
	}
	if os.IsExist(err) {
		if info, lerr := os.Lstat(p); lerr == nil && info.Mode().IsRegular() {
			return nil
		}
	}
	return err
}

func (f *RepoFilter) Track(dir string) error {
	if err := os.Remove(MarkerPath(dir)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// projectDirOf takes the agent's encoded project directory out of a relative path. Only a real
// projects/<encoded-cwd> segment counts.
func projectDirOf(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, seg := range parts {
		if seg == "projects" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func (f *RepoFilter) probeProjectDirCWD(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if p, ok := probeCWD(filepath.Join(dir, e.Name()), f.probe); ok {
			if cwd := cleanCWD(p); cwd != "" {
				return cwd
			}
		}
	}
	return ""
}

// claudeSessionIDFromRel extracts the session UUID from file-history/<sid>/... or todos/<sid>[-...].json.
func claudeSessionIDFromRel(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) >= 3 && parts[0] == "file-history" && parts[1] != "" && parts[1] != ".." {
		return parts[1]
	}
	if len(parts) == 2 && parts[0] == "todos" {
		name := strings.TrimSuffix(parts[1], ".json")
		if len(name) >= 36 && name[8] == '-' && name[13] == '-' && name[18] == '-' && name[23] == '-' {
			return name[:36]
		}
	}
	return ""
}

func (f *RepoFilter) claudeSessionCWD(root, sessionID string) string {
	key := root + "\x00" + sessionID
	if cwd, hit := f.sessionCWDs[key]; hit {
		return cwd
	}
	entries, err := os.ReadDir(filepath.Join(root, "projects"))
	if err != nil {
		f.sessionCWDs[key] = ""
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, "projects", e.Name(), sessionID+".jsonl")
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if raw, ok := probeCWD(p, f.probe); ok {
			if cwd := cleanCWD(raw); cwd != "" {
				f.sessionCWDs[key] = cwd
				return cwd
			}
		}
	}
	f.sessionCWDs[key] = ""
	return ""
}

// probeCWD reads the first cwd-shaped value out of the head of a file, bounded on purpose: the client does not parse.
func probeCWD(path string, probe *CWDProbe) (string, bool) {
	head, _, err := readHead(path, cwdScanBytes)
	if err != nil {
		return "", false
	}

	for line := range strings.SplitSeq(string(head), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		for _, field := range probe.Fields {
			if v, ok := lookupField(rec, field); ok && v != "" {
				return v, true
			}
		}
	}
	return "", false
}

// lookupField resolves a dotted field name, so a config can name payload.cwd as easily as cwd.
func lookupField(rec map[string]json.RawMessage, field string) (string, bool) {
	parts := strings.Split(field, ".")
	current := rec
	for i, part := range parts {
		raw, ok := current[part]
		if !ok {
			return "", false
		}
		if i == len(parts)-1 {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return "", false
			}
			return s, true
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(raw, &nested); err != nil {
			return "", false
		}
		current = nested
	}
	return "", false
}

// findGitDir walks up from cwd to the checkout root holding .git and the repository's
// COMMON git dir: a linked worktree's own gitdir holds no config, and its commondir
// names the one that does.
func findGitDir(cwd string, ceiling string) (root, common string, ok bool) {
	if !filepath.IsAbs(cwd) {
		return "", "", false
	}
	dir := filepath.Clean(cwd)
	for dir != ceiling {
		candidate := filepath.Join(dir, ".git")
		info, err := os.Lstat(candidate)
		if err == nil {
			if info.IsDir() {
				return dir, candidate, true
			}
			// A worktree: .git is a file holding "gitdir: <path>".
			if target, ok := gitPointer(candidate, "gitdir:", dir); ok {
				return dir, gitCommonDir(target), true
			}
			return "", "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
		dir = parent
	}
	return "", "", false
}

// gitPointer reads one of git's pointer files (a "gitdir:" line, or commondir's bare
// path) and resolves it against base.
func gitPointer(file, prefix, base string) (string, bool) {
	body, _, err := platform.ReadWhole(file, 64<<10)
	if err != nil {
		return "", false
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(body)), prefix)
	target = filepath.FromSlash(strings.TrimSpace(target))
	if !ok || target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(base, target)
	}
	return filepath.Clean(target), true
}

// gitCommonDir follows a linked worktree's commondir; none means this is the common dir.
func gitCommonDir(gitDir string) string {
	if common, ok := gitPointer(filepath.Join(gitDir, "commondir"), "", gitDir); ok {
		return common
	}
	return gitDir
}

// mainWorktreeDir is the checkout holding the common git dir; "" for a bare repository,
// which has no working tree to mark.
func mainWorktreeDir(commonDir string) string {
	if filepath.Base(commonDir) == ".git" {
		return filepath.Dir(commonDir)
	}
	return ""
}
