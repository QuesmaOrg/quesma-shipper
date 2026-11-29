package sources

// Claude Code keys its store by an encoded working directory (projects/<enc>) and by session id
// (file-history/<sid>, todos/<sid>-*), so a file that names no folder is attributed through its
// project directory: a transcript's head, then a remembered name, then the name decoded on disk.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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
	if cwd := f.projectHead(root, enc); cwd != "" {
		return cwd
	}
	return f.projectByName(enc)
}

// The first top-level transcript in name order that names a cwd answers; a miss is cached too.
func (f *RepoFilter) projectHead(root, enc string) string {
	key := root + "\x00" + enc
	if cwd, hit := f.cwds[key]; hit {
		return cwd
	}
	if f.probe == nil {
		return ""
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

// projectByName answers for a project with no transcript left: the remembered folder this literal
// name attributed to (the deepest), else the name decoded against the disk.
func (f *RepoFilter) projectByName(enc string) string {
	best := ""
	for dir, r := range f.mem.folders {
		if slices.Contains(r.ProjectDirs, enc) && (len(dir) > len(best) || len(dir) == len(best) && dir < best) {
			best = dir
		}
	}
	if best != "" {
		return best
	}
	matches, hit := f.decoded[enc]
	if !hit {
		matches = f.decodeProject(enc)
		f.decoded[enc] = matches
	}
	// The encoding is lossy (a-b, a/b and a.b read alike), so a marked folder wins a tie.
	for _, m := range matches {
		if _, ok := f.Marker(m); ok {
			return m
		}
	}
	if len(matches) == 1 {
		return matches[0]
	}
	return ""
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

// decodeProject finds the existing folders whose path encodes to enc, from home as given and as
// resolved, and from the filesystem root. It lists only directories on a matching path, and never
// follows a symlink.
func (f *RepoFilter) decodeProject(enc string) []string {
	var out []string
	var walk func(dir, rest string)
	walk = func(dir, rest string) {
		rest, ok := strings.CutPrefix(rest, "-")
		if !ok {
			return
		}
		for _, name := range f.subdirs(dir) {
			e := encodeProjectDir(name)
			switch child := filepath.Join(dir, name); {
			case e == rest:
				out = append(out, child)
			case strings.HasPrefix(rest, e+"-"):
				walk(child, rest[len(e):])
			}
		}
	}
	starts := []string{f.home}
	if resolved, err := filepath.EvalSymlinks(f.home); err == nil {
		starts = append(starts, resolved)
	}
	for _, home := range starts {
		rest, ok := strings.CutPrefix(enc, encodeProjectDir(home))
		switch {
		case home == "" || !ok:
		case rest == "":
			out = append(out, home)
		default:
			walk(home, rest)
		}
	}
	// A Windows name does not say where its volume ends, so there only home is a start.
	if runtime.GOOS != "windows" {
		walk(string(filepath.Separator), enc)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// A directory that cannot be listed has no subdirectories: that branch of the decode ends.
func (f *RepoFilter) subdirs(dir string) []string {
	if names, hit := f.listings[dir]; hit {
		return names
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	f.listings[dir] = names
	return names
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
			sid = leadingUUID(parts[1])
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

func leadingUUID(name string) string {
	const shape = "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx"
	if len(name) < len(shape) {
		return ""
	}
	for i := range len(shape) {
		c := name[i]
		hexDigit := c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
		if (shape[i] == '-') != (c == '-') || shape[i] == 'x' && !hexDigit {
			return ""
		}
	}
	return name[:len(shape)]
}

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
	// A name the loader would refuse is left out: recorded, it would stop every run at Save.
	if enc != "" && !strings.ContainsAny(enc, `/\`) {
		r.ProjectDirs = insertSorted(r.ProjectDirs, enc)
	}
}
