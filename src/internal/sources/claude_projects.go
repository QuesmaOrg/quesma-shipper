package sources

// Claude Code keys its store by an encoded working directory (projects/<enc>) and by session id
// (file-history/<sid>, todos/<sid>-*), so a file that names no folder is attributed through its
// project directory: a transcript's head, then a name recorded for a remembered folder.

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	claudeTranscripts = "claude-code-transcripts"
	claudeContext     = "claude-code-context"
)

func claudeProjectDir(src Resolved, c Candidate) string {
	parts := strings.Split(filepath.ToSlash(c.RelPath), "/")
	if src.ID != claudeTranscripts || len(parts) < 3 || parts[0] != "projects" {
		return ""
	}
	return parts[1]
}

// transcriptCWD asks a session's own transcript first, since two folders can share one project
// directory name, and the project for the rest: a spill file or sidecar is walked ahead of it.
func (f *RepoFilter) transcriptCWD(src Resolved, c Candidate, enc string) string {
	transcript := strings.HasSuffix(c.RelPath, ".jsonl")
	if transcript && strings.Count(filepath.ToSlash(c.RelPath), "/") == 2 {
		if cwd := f.fileCWD(c.Path); cwd != "" {
			return cwd
		}
	}
	if parts := strings.Split(filepath.ToSlash(c.RelPath), "/"); len(parts) > 3 {
		if cwd := f.fileCWD(filepath.Join(src.Root, "projects", enc, parts[2]+".jsonl")); cwd != "" {
			return cwd
		}
	}
	if cwd := f.projectHead(src.Root, enc); cwd != "" {
		return cwd
	}
	// Only a transcript speaks for itself: a spill file is tool output.
	if transcript {
		if cwd := f.fileCWD(c.Path); cwd != "" {
			f.cwds[src.Root+"\x00"+enc] = cwd
			return cwd
		}
	}
	return f.projectByName(enc)
}

func (f *RepoFilter) projectCWD(root, enc string) string {
	return cmp.Or(f.projectHead(root, enc), f.projectByName(enc))
}

// The first top-level transcript in name order that names a cwd answers; a miss is cached too.
func (f *RepoFilter) projectHead(root, enc string) string {
	key := root + "\x00" + enc
	if cwd, hit := f.cwds[key]; hit {
		return cwd
	}
	dir := filepath.Join(root, "projects", enc)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if cwd := f.fileCWD(filepath.Join(dir, e.Name())); cwd != "" {
			f.cwds[key] = cwd
			return cwd
		}
	}
	f.cwds[key] = ""
	return ""
}

func (f *RepoFilter) fileCWD(path string) string {
	if cwd, hit := f.cwds[path]; hit {
		return cwd
	}
	cwd := ""
	if p, ok := probeCWD(path, f.probe); ok {
		cwd = cleanCWD(p)
	}
	f.cwds[path] = cwd
	return cwd
}

// projectByName answers for a project with no transcript left: the deepest remembered folder recorded under this name.
func (f *RepoFilter) projectByName(enc string) string {
	best := ""
	for dir, r := range f.folders {
		// Resolving a name by listing the disk was removed on purpose; do not add it back.
		if slices.Contains(r.ProjectDirs, enc) && (len(dir) > len(best) || len(dir) == len(best) && dir < best) {
			best = dir
		}
	}
	return best
}

// encodeProjectDir is Claude Code's directory name for a working directory: every UTF-16 unit
// outside [A-Za-z0-9] becomes "-".
func encodeProjectDir(path string) string {
	var b strings.Builder
	for _, r := range path {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r > 0xFFFF:
			b.WriteString("--")
		default:
			b.WriteByte('-')
		}
	}
	return b.String()
}

// sessionIndex is by name alone; failed is a project directory that could not be listed, so a miss proves nothing.
type sessionIndex struct {
	projects map[string][]string
	failed   string
	err      error
}

func (f *RepoFilter) sessionsOf(root string) *sessionIndex {
	if idx, hit := f.sessions[root]; hit {
		return idx
	}
	idx := &sessionIndex{projects: map[string][]string{}}
	f.sessions[root] = idx
	projects := filepath.Join(root, "projects")
	// The walk does not follow a symlink below the root, so neither does the index.
	if info, err := os.Lstat(projects); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return idx
	}
	list := func(dir string) []fs.DirEntry {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) && idx.err == nil {
			idx.failed, idx.err = dir, err
		}
		return entries
	}
	for _, p := range list(projects) {
		if !p.IsDir() {
			continue
		}
		for _, e := range list(filepath.Join(projects, p.Name())) {
			if sid, ok := strings.CutSuffix(e.Name(), ".jsonl"); ok && e.Type().IsRegular() {
				idx.projects[sid] = append(idx.projects[sid], p.Name())
			}
		}
	}
	return idx
}

// bySession marks a file-history or todos file, which names only its session.
type contextFolder struct {
	cwd, project string
	bySession    bool
	failed       string
	err          error
}

func (f *RepoFilter) contextFolder(src Resolved, c Candidate) contextFolder {
	parts := strings.Split(filepath.ToSlash(c.RelPath), "/")
	sid := ""
	switch parts[0] {
	case "projects":
		if len(parts) < 3 {
			return contextFolder{}
		}
		return contextFolder{cwd: f.projectCWD(src.Root, parts[1]), project: parts[1]}
	case "file-history":
		if len(parts) > 2 {
			sid = parts[1]
		}
	case "todos":
		if len(parts) > 1 {
			sid = todoSession.FindString(parts[1])
		}
	default:
		return contextFolder{}
	}
	out := contextFolder{bySession: true}
	if sid == "" {
		return out
	}
	idx := f.sessionsOf(src.Root)
	encs := idx.projects[sid]
	if len(encs) == 0 {
		out.failed, out.err = idx.failed, idx.err
		return out
	}
	// A session found in several project directories: a marked folder wins, else the first known.
	for _, enc := range encs {
		cwd := f.fileCWD(filepath.Join(src.Root, "projects", enc, sid+".jsonl"))
		if cwd == "" {
			cwd = f.projectCWD(src.Root, enc)
		}
		if cwd == "" {
			continue
		}
		if out.cwd == "" {
			out.cwd, out.project = cwd, enc
		}
		if len(encs) == 1 {
			break
		}
		if _, marked := f.Marker(cwd); marked {
			out.cwd, out.project = cwd, enc
			break
		}
	}
	return out
}

var todoSession = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`)

// Unknown holds a file-history or todos file whose folder could not be established; an error
// names a project directory that could not be listed, which makes the file unreadable, not held.
func (f *RepoFilter) Unknown(src Resolved, c Candidate) (held bool, failed string, err error) {
	if f == nil || src.ID != claudeContext {
		return false, "", nil
	}
	at := f.contextFolder(src, c)
	if !at.bySession || at.cwd != "" {
		return false, "", nil
	}
	if at.err != nil {
		return false, at.failed, at.err
	}
	return true, "", nil
}

func (f *RepoFilter) noteProject(r *UntrackedFolder, src Resolved, c Candidate) {
	enc := claudeProjectDir(src, c)
	if src.ID == claudeContext {
		enc = f.contextFolder(src, c).project
	}
	// A name the store would refuse is left out: recorded, it would stop every run there.
	if enc != "" && !strings.ContainsAny(enc, `/\`) {
		r.ProjectDirs = insertSorted(r.ProjectDirs, enc)
	}
}
