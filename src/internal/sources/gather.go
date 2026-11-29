// Package sources discovers candidates and loads their content when the engine requests it.
package sources

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/klauspost/compress/zstd"

	"github.com/QuesmaOrg/quesma-shipper/internal/formats"
	"github.com/QuesmaOrg/quesma-shipper/internal/platform"
)

// HealthState is the per-source discovery verdict, aliased so gather and the heartbeat document agree on one set of strings.
type HealthState = formats.HealthState

const (
	AgentAbsent            = formats.AgentAbsent
	RootPresentNoMatch     = formats.RootPresentNoMatch
	MatchPresentUnreadable = formats.MatchPresentUnreadable
	Collected              = formats.Collected
)

type SniffResult = formats.SniffResult

const (
	SniffOK              = formats.SniffOK
	SniffEmpty           = formats.SniffEmpty
	SniffUnexpectedShape = formats.SniffUnexpectedShape
	SniffUnreadable      = formats.SniffUnreadable
)

// Candidate is one discovered file or generated payload.
type Candidate struct {
	// CWD is available without opening a virtual database-backed transcript.
	CWD string
	// Repository is the git repository the session ran in, filled by the engine after discovery.
	Repository *formats.Repository
	// AlwaysLoad skips stat-only change detection for mutable database snapshots.
	AlwaysLoad bool

	// Path is absolute for files, or a stable name for generated content.
	Path string

	// RelPath is relative to the resolved root and derives the mirror key, so a store that moves keeps its keys.
	RelPath string

	// Identity is the logical object this file is one form of (a session across live, archived
	// and compressed paths); empty means the path is the identity.
	Identity string

	// Series shares change detection across generated snapshots that each keep their own object key.
	Series string

	Load func(context.Context) (Payload, error)
	// Open is available only when the engine can scrub this source incrementally.
	Open func(context.Context) (Stream, error)

	Size  int64
	MTime time.Time
}

type Payload struct {
	Bytes   []byte
	MTime   time.Time
	Warning string

	// Compare, when set, is what change detection hashes instead of Bytes.
	Compare []byte
}

func fileLoader(path string, maxBytes int64) func(context.Context) (Payload, error) {
	return func(ctx context.Context) (Payload, error) {
		if err := ctx.Err(); err != nil {
			return Payload{}, err
		}
		read := platform.ReadWhole
		if IsZstd(path) {
			read = readZstd
		}
		raw, info, err := read(path, maxBytes)
		if err != nil {
			return Payload{}, err
		}
		return Payload{Bytes: raw, MTime: info.ModTime()}, nil
	}
}

// zstdMaxWindow bounds decoder memory against a crafted frame header; it is zstd --long's default window.
const zstdMaxWindow = 1 << 27

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// IsZstd says a path is loaded by decoding it, so its stat size is not what it holds.
func IsZstd(path string) bool { return strings.HasSuffix(path, ".zst") }

// newZstdReader refuses a .zst path that is not a zstd stream, so it can never ship as opaque bytes.
// It also returns the first frame's declared content size, 0 when absent: a pre-size hint only.
func newZstdReader(f io.Reader, path string) (*zstd.Decoder, int64, error) {
	br := bufio.NewReader(f)
	head, err := br.Peek(zstd.HeaderMaxSize)
	if err != nil && !errors.Is(err, io.EOF) || !bytes.HasPrefix(head, zstdMagic) {
		return nil, 0, fmt.Errorf("%s: .zst file does not start with zstd magic", path)
	}
	contentSize, _, _ := declaredSize(head)
	dec, err := zstd.NewReader(br, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstdMaxWindow))
	if err != nil {
		return nil, 0, fmt.Errorf("%s: zstd reader: %w", path, err)
	}
	return dec, contentSize, nil
}

// readZstd is ReadWhole over the decoded stream: max_file_bytes caps what the pipeline holds, which is the decoded size.
func readZstd(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if maxBytes <= 0 {
		return nil, nil, fmt.Errorf("%s: no max_file_bytes to bound the decoded size", path)
	}
	f, info, err := platform.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	dec, contentSize, err := newZstdReader(f, path)
	if err != nil {
		return nil, info, err
	}
	defer dec.Close()

	var buf bytes.Buffer
	// Pre-size like ReadWhole so a large rollout is not held twice while the buffer doubles.
	if contentSize > 0 {
		buf.Grow(int(min(contentSize, maxBytes)) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(io.LimitReader(dec, maxBytes+1)); err != nil {
		return nil, info, fmt.Errorf("%s: zstd decode: %w", path, err)
	}
	body := buf.Bytes()
	if int64(len(body)) > maxBytes {
		return nil, info, fmt.Errorf("%w: %s: decoded size exceeds max_file_bytes %d",
			platform.ErrTooLarge, path, maxBytes)
	}
	return body, info, nil
}

// LoadBytes is what loading c holds, for the in-flight memory gate: a .zst holds its decoded size, so it is
// charged its declared content size when the file is one such frame, else maxBytes, capped at maxBytes.
func LoadBytes(c Candidate, maxBytes int64) int64 {
	if !IsZstd(c.Path) || maxBytes <= 0 {
		return c.Size
	}
	f, info, err := platform.Open(c.Path)
	if err != nil {
		// Load fails on it and names the path; until then assume the worst.
		return maxBytes
	}
	defer f.Close()
	if size, ok := singleFrameSize(f, info.Size()); ok && size < maxBytes {
		return size
	}
	return maxBytes
}

// singleFrameSize is the declared content size of a .zst that is exactly one frame. The decoder
// reads every concatenated frame, so bytes past the first make its declaration a lower bound.
func singleFrameSize(r io.ReaderAt, fileSize int64) (int64, bool) {
	var head [zstd.HeaderMaxSize]byte
	n, _ := r.ReadAt(head[:], 0)
	size, h, ok := declaredSize(head[:n])
	if !ok {
		return 0, false
	}
	end := int64(h.HeaderSize)
	for last := false; !last; {
		var bh [3]byte
		if _, err := r.ReadAt(bh[:], end); err != nil {
			return 0, false
		}
		v := uint32(bh[0]) | uint32(bh[1])<<8 | uint32(bh[2])<<16
		last = v&1 == 1
		n := int64(v >> 3)
		if (v>>1)&3 == 1 {
			// An RLE block stores its one repeated byte; the size field is the decoded length.
			n = 1
		}
		end += 3 + n
	}
	if h.HasCheckSum {
		end += 4
	}
	return size, end == fileSize
}

// declaredSize is the frame header's content size; ok is false when the header is bad or has none.
func declaredSize(head []byte) (int64, zstd.Header, bool) {
	var h zstd.Header
	if h.Decode(head) != nil || !h.HasFCS || h.FrameContentSize > math.MaxInt64 {
		return 0, h, false
	}
	return int64(h.FrameContentSize), h, true
}

// Discovery is what one source's discovery pass found, plus why.
type Discovery struct {
	Health HealthState

	// Deferred means inspection skipped a check that requires collection.
	Deferred bool

	// SniffFailures counts sampled files that were unreadable or the wrong shape; it is a source-wide verdict only when every sample failed.
	SniffFailures int

	// Oversize lists files the size cap excluded. Reported even on a healthy source: they never ship and the store's reaper deletes them.
	Oversize []Oversize

	// Unreadable counts what the walk could not look at. Reported even on a healthy source: a skipped subtree never ships again.
	Unreadable int

	// UnreadableExample is the first path that failed, and UnreadableReason its error.
	UnreadableExample string
	UnreadableReason  string

	// Sniff is the shape verdict for the sampled candidates. It lands verbatim in manifests, heartbeats and doctor output.
	Sniff SniffResult

	// AgentVersion is read from the store itself, making a downstream parse-failure spike attributable to an agent release.
	AgentVersion string

	// Candidates are oldest-first: for a source with a reaper, the files closest to deletion cannot be collected later.
	Candidates []Candidate

	// Reason explains a non-collected health state, for doctor and the heartbeat.
	Reason string

	// Ignored says the ignore list dropped something, so a source emptied by it is not
	// mistaken for drift. A bool: no file of an ignored repository is counted or named.
	Ignored bool

	// Held counts files kept back because the folder their session ran in could not be established.
	Held int
}

// Request is everything a discovery pass is given; each primitive uses a different slice of it.
type Request struct {
	Source Resolved

	// All is every resolved source, for a primitive whose input is another source's files.
	All []Resolved

	// Deny is install-wide: the compiled list plus served additions, not something a source configures.
	Deny *List

	// Ignore drops candidates of an ignored repository. Install-wide like Deny; nil
	// means nothing is ignored.
	Ignore *RepoFilter

	// StateDir is the ONLY place a primitive may write its derived artifacts, never inside an agent's store.
	StateDir string

	// Username is the OS user a generated record swaps for the path placeholder; the engine's own value, so record and manifest agree.
	Username string

	Now      func() time.Time
	Interval time.Duration

	Context context.Context
	Env     Env
	Capture bool
}

// Primitive discovers candidates for one source. Config can never introduce one: primitives are code, sources are data.
type Primitive interface {
	Discover(req Request) (Discovery, error)
}

// Registry is the compiled primitive set.
type Registry struct {
	primitives map[string]Primitive
}

// NewRegistry builds the registry. Reserved names (acp, cloud_pull) are absent by construction, so a source naming one fails validation.
func NewRegistry() *Registry {
	return &Registry{primitives: map[string]Primitive{
		// file_glob: append-only JSONL stores (a .zst file is decoded on load), copied config files, spill directories.
		"file_glob":    globPrimitive{},
		"account":      &Accounts{},
		"cursor_usage": &CursorUsage{},
		"sidecar":      sessionDispatch{},
		// metadata_only: records the shipper writes about its own decisions, no file behind them.
		"metadata_only": untrackedRecords{},
	}}
}

// For returns the primitive a source declares.
func (r *Registry) For(gather string) (Primitive, error) {
	p, ok := r.primitives[gather]
	if !ok {
		return nil, fmt.Errorf("gather: no compiled primitive %q", gather)
	}
	return p, nil
}

// globPrimitive walks a root and matches include globs.
type globPrimitive struct{}

func (p globPrimitive) Discover(req Request) (Discovery, error) {
	return discoverByGlob(req)
}

func discoverByGlob(req Request) (Discovery, error) {
	src := req.Source
	d := Discovery{Health: AgentAbsent}

	if src.Root == "" {
		d.Reason = cmp.Or(src.RootUnresolvedReason, "no candidate root resolved")
		return d, nil
	}

	identity, err := src.Identity.compile()
	if err != nil {
		return d, fmt.Errorf("source %s: %w", src.ID, err)
	}
	matched, oversize, bad, ignored, held := walkGlobs(src, req.Deny, req.Ignore)
	matched = collapseIdentities(matched, identity)
	d.Oversize, d.Ignored, d.Held = oversize, ignored, held
	d.Unreadable, d.UnreadableExample = bad.count, bad.example
	d.UnreadableReason = bad.reason()

	if len(matched) == 0 {
		// Root present, globs matched nothing: probable drift, and never to be confused with agent_absent.
		d.Health = RootPresentNoMatch
		d.Reason = fmt.Sprintf("root %s exists but no file matched %v", src.Root, src.Include)
		switch {
		case bad.count > 0:
			d.Health = MatchPresentUnreadable
			d.Reason = bad.reason()
		case d.Ignored && d.Held > 0:
			d.Reason = ignoredOrHeldReason
		case d.Ignored:
			d.Reason = ignoredReason
		case d.Held > 0:
			d.Reason = heldReason
		case len(oversize) > 0:
			// Every match was over the cap: saying "no file matched" would send the reader to their globs instead.
			d.Health = MatchPresentUnreadable
			d.Reason = fmt.Sprintf("%d file(s) matched but every one is over the %d-byte cap",
				len(oversize), src.MaxFileBytes)
		}
		return d, nil
	}

	// Oldest first: for a source with a known reaper these are the ones closest to deletion.
	slices.SortFunc(matched, oldestFirst)

	d.Candidates = matched
	d.Health = Collected
	// Sampled, not single-file: the source is condemned only if EVERY sample fails, since one bad file is the per-file path's problem.
	d.Sniff, d.AgentVersion, d.SniffFailures = sniffSample(matched, src.Sniff)
	if d.Sniff == SniffUnreadable || d.Sniff == SniffUnexpectedShape {
		// Found but unusable: a store that switched substrate lands here rather than shipping garbage.
		d.Health = MatchPresentUnreadable
		d.Reason = fmt.Sprintf("shape sniff failed on every one of %d sampled files; last was %s",
			d.SniffFailures, d.Sniff)
		d.Candidates = nil
	}
	return d, nil
}

// collapseIdentities keeps one form per identity: the newest, since a resumed session may be
// the compressed copy; on an mtime tie plaintext (cheaper to read), then the lowest RelPath, so
// walk order never decides.
func collapseIdentities(matched []Candidate, identity *regexpIdentity) []Candidate {
	if identity == nil {
		return matched
	}
	at := map[string]int{}
	out := matched[:0]
	for _, c := range matched {
		c.Identity = identity.of(c.RelPath)
		i, seen := at[c.Identity]
		switch {
		case c.Identity == "":
			out = append(out, c)
		case !seen:
			at[c.Identity] = len(out)
			out = append(out, c)
		case preferForm(c, out[i]) < 0:
			out[i] = c
		}
	}
	return out
}

func preferForm(a, b Candidate) int {
	if c := b.MTime.Compare(a.MTime); c != 0 {
		return c
	}
	if za, zb := IsZstd(a.RelPath), IsZstd(b.RelPath); za != zb {
		if za {
			return 1
		}
		return -1
	}
	return strings.Compare(a.RelPath, b.RelPath)
}

// ignoredReason explains a source emptied by the ignore list: the config working, not drift.
const ignoredReason = "every file this source found belongs to a repository you are not tracking"

// heldReason explains a source emptied by files whose folder is unknown; it names no file.
const (
	heldReason          = "for every file this source found, the folder could not be established (usually the transcript is gone)"
	ignoredOrHeldReason = "every file this source found belongs to a repository you are not tracking, or its folder could not be established (usually the transcript is gone)"
)

// unreadable is what a walk could not look at, counted rather than collapsed into a single error.
type unreadable struct {
	count   int
	example string
	err     error
}

// note counts a failure and keeps the first as the example.
func (u *unreadable) note(path string, err error) {
	u.count++
	if u.err == nil {
		u.example, u.err = path, err
	}
}

func (u unreadable) reason() string {
	if u.count == 0 {
		return ""
	}
	if u.count == 1 {
		return fmt.Sprintf("%s: %v", u.example, u.err)
	}
	return fmt.Sprintf("%d paths unreadable, first %s: %v", u.count, u.example, u.err)
}

// walkGlobs walks the root once against the globs, the deny list and the ignore list
// (the last two returns say whether ignore dropped anything and how many files it held back);
// symlinks below the root are never followed, which pairs with O_NOFOLLOW at open time.
func walkGlobs(src Resolved, deny *List, ignore *RepoFilter) ([]Candidate, []Oversize, unreadable, bool, int) {
	var out []Candidate
	var oversize []Oversize
	var bad unreadable
	include, exclude := normalizeGlobs(src.Include), normalizeGlobs(src.Exclude)
	ignored, held := false, 0

	// Dir to its resolved form: a candidate is never a symlink, so resolving the parent answers for every file in it.
	resolvedDirs := map[string]string{}
	resolveDir := func(dir string) string {
		if r, ok := resolvedDirs[dir]; ok {
			return r
		}
		r, err := filepath.EvalSymlinks(dir)
		if err != nil {
			r = ""
		}
		resolvedDirs[dir] = r
		return r
	}

	// resolveName is one file's resolved spelling, or "" when the parent resolves to itself or not at all.
	resolveName := func(p string) string {
		dir := filepath.Dir(p)
		if dir == "" {
			return ""
		}
		rdir := resolveDir(dir)
		if rdir == "" || rdir == dir {
			return ""
		}
		return filepath.Join(rdir, filepath.Base(p))
	}

	// The ROOT may be a symlink, and only the root: ~/.claude -> ~/dotfiles/claude is what stow and chezmoi
	// produce, and WalkDir would lstat it and descend into nothing. Entries inside are still not followed, and
	// the resolved root is re-checked against the deny list.
	root := src.Root
	if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil && resolved != root {
		if deny != nil {
			if denied, pattern := deny.Match(resolved); denied {
				bad.note(root, fmt.Errorf("root resolves to %s, which the deny list refuses (%s)",
					resolved, pattern))
				return out, oversize, bad, ignored, held
			}
		}
		root = resolved
	}

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A permission denial deep in a store must not abort the walk; what could not be read is counted.
			bad.note(path, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			// MatchTree, not Match: only a whole-tree pattern licenses pruning, and the per-file check below stays the authority.
			if deny != nil {
				if denied, _ := deny.MatchTree(path); denied {
					return fs.SkipDir
				}
			}
			return nil
		}
		// Type() reports the entry's own type without following it.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		if !matchesAny(rel, include) || matchesAny(rel, exclude) {
			return nil
		}
		// The path as the operator spells it: what downstream records, and what the deny list is written against.
		named := filepath.Join(src.Root, rel)

		if deny != nil {
			// BOTH spellings: the walk may run under a resolved root (~/.claude -> ~/dotfiles/claude, /var -> /private/var),
			// so a rule written against one does not match a string built from the other. A file is denied if EITHER name is.
			if denied, _ := deny.MatchPair(path, resolveName(path)); denied {
				return nil
			}
			if named != path {
				if denied, _ := deny.MatchPair(named, resolveName(named)); denied {
					return nil
				}
			}
		}

		// Before the size cap, so an ignored repository's oversized file is not reported
		// by name either.
		if ignore.Match(src, Candidate{Path: named, RelPath: rel}) {
			ignored = true
			return nil
		}
		// A folder that cannot be established may be one that is not tracked, so the file waits.
		if unknown, failed, uerr := ignore.Unknown(src, Candidate{Path: named, RelPath: rel}); uerr != nil {
			bad.note(failed, uerr)
			return nil
		} else if unknown {
			held++
			return nil
		}

		info, infoErr := d.Info()
		if infoErr != nil {
			bad.note(path, infoErr)
			return nil
		}
		if src.MaxFileBytes > 0 && info.Size() > src.MaxFileBytes {
			// Over the budget: counted on its own channel, since a policy decision is not a path that could not be read.
			oversize = append(oversize, Oversize{
				RelPath: rel, Size: info.Size(), Limit: src.MaxFileBytes,
			})
			return nil
		}

		// Reported under the CONFIGURED root, not the resolved one: native_path, the audit log and the state key must
		// keep the operator's spelling, or resolving a symlink orphans every fingerprint in the archive.
		var open func(context.Context) (Stream, error)
		limit := src.MaxFileBytes
		if len(src.Enrichers) == 0 && src.Sniff != nil && src.Sniff.Kind == "jsonl" && streamablePath(named) && (src.Scrub == nil || *src.Scrub) {
			open = fileStream(named, limit)
			// A .zst with no cap keeps its 0 on both paths, so readZstd refuses it as it does on main.
			if limit > StreamThreshold || limit <= 0 && !IsZstd(named) {
				limit = StreamThreshold
			}
		}
		out = append(out, Candidate{
			Open:    open,
			Load:    fileLoader(named, limit),
			Path:    named,
			RelPath: rel,
			Size:    info.Size(),
			MTime:   info.ModTime().UTC(),
		})
		return nil
	})
	// A walk that failed at the root: WalkDir's own error, which the callback never saw.
	if err != nil && bad.err == nil {
		bad.note(src.Root, err)
	}
	return out, oversize, bad, ignored, held
}

// Oversize is one file the size cap kept out of a run.
type Oversize = formats.OversizeFile

// matchesAny expects patterns already normalised by normalizeGlobs.
func matchesAny(rel string, patterns []string) bool {
	for _, p := range patterns {
		if ok, err := doublestar.Match(p, rel); err == nil && ok {
			return true
		}
	}
	return false
}

func normalizeGlobs(globs []string) []string {
	out := make([]string, len(globs))
	for i, g := range globs {
		out[i] = strings.TrimPrefix(filepath.ToSlash(g), "/")
	}
	return out
}

// sniff runs the catalog's shape assertion: shape, never semantics, so a drifted format is a data fix rather than a release.
func sniff(path string, spec *Sniff) (SniffResult, string) {
	if spec == nil || spec.Kind == "" || spec.Kind == "none" {
		return SniffOK, ""
	}

	budget := spec.MaxScanBytes
	if budget <= 0 {
		budget = 64 << 10
	}
	// Whether the head stopped at the budget or at end of file changes what a missing newline means.
	head, truncated, err := readHead(path, budget)
	if err != nil {
		return SniffUnreadable, ""
	}
	if len(head) == 0 {
		return SniffEmpty, ""
	}

	switch spec.Kind {
	case "jsonl":
		return sniffJSONL(head, truncated)
	case "json":
		if body := bytes.TrimLeft(head, " \t\n\r"); len(body) == 0 || (body[0] != '{' && body[0] != '[') {
			return SniffUnexpectedShape, ""
		}
		return SniffOK, ""
	case "magic":
		want, err := hex.DecodeString(spec.MagicHex)
		if err != nil || !bytes.HasPrefix(head, want) {
			return SniffUnexpectedShape, ""
		}
		return SniffOK, ""
	case "text":
		if bytes.IndexByte(head, 0) >= 0 {
			return SniffUnexpectedShape, ""
		}
		return SniffOK, ""
	default:
		return SniffOK, ""
	}
}

// readHead returns up to budget bytes of content, decoded for a .zst path, and whether more follows.
func readHead(path string, budget int64) ([]byte, bool, error) {
	f, info, err := platform.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	if info.Size() == 0 {
		return nil, false, nil
	}
	if IsZstd(path) {
		dec, _, err := newZstdReader(f, path)
		if err != nil {
			return nil, false, err
		}
		defer dec.Close()
		head := make([]byte, budget+1)
		n, err := io.ReadFull(dec, head)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			return nil, false, fmt.Errorf("%s: zstd decode: %w", path, err)
		}
		return head[:min(int64(n), budget)], int64(n) > budget, nil
	}
	buf := make([]byte, min(budget, info.Size()))
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, false, err
	}
	return buf[:n], info.Size() > int64(n), nil
}

// sniffSampleSize is how many files are asked before condemning a source, spread across the ordering rather than taken from one end.
const sniffSampleSize = 5

// sniffSample asks several files and returns the best answer. Deterministic: a source must not oscillate across ticks.
func sniffSample(matched []Candidate, spec *Sniff) (SniffResult, string, int) {
	if len(matched) == 0 {
		return SniffUnreadable, "", 0
	}
	idx := sampleIndexes(len(matched), sniffSampleSize)

	var best, okResult SniffResult
	failures, ok, version := 0, false, ""
	// Scan the whole sample so every unreadable file is counted, and take the version from the
	// newest readable one (idx ascends by mtime): the closest proxy for the current install.
	for i, at := range idx {
		result, agentVersion := sniff(matched[at].Path, spec)
		if result == SniffUnreadable || result == SniffUnexpectedShape {
			failures++
			if i == 0 {
				best = result
			}
			continue
		}
		ok, okResult, version = true, result, agentVersion
	}
	if !ok {
		return best, "", failures
	}
	return okResult, version, failures
}

// sampleIndexes picks up to n positions spread evenly across length, always including the first and the last.
func sampleIndexes(length, n int) []int {
	if length <= n {
		out := make([]int, length)
		for i := range out {
			out[i] = i
		}
		return out
	}
	out := make([]int, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, i*(length-1)/(n-1))
	}
	return out
}

func oldestFirst(a, b Candidate) int {
	if c := a.MTime.Compare(b.MTime); c != 0 {
		return c
	}
	return strings.Compare(a.RelPath, b.RelPath)
}
