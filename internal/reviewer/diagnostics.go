package reviewer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
	"golang.org/x/sys/unix"
)

// DiagnosticSource declares an already-emitted native surface. Root is an
// invocation-owned directory, Path is relative to it, and Pattern, when set,
// selects rotating basenames in Path. No paths supplied by native output enter
// this boundary. A named "source" pattern group identifies an active basename
// with numbered backups; oldest-first segments share record/PEM screening state.
// Stream identifies the existing private evidence stream.
type DiagnosticSource struct {
	Root, Path, Stream string
	Pattern            *regexp.Regexp
	Optional           bool
	// AllowEmptyRecreation is reserved for detached dispatch capture files
	// that Agent Layer unlinks/recreates on a safe pre-start failure.
	AllowEmptyRecreation bool
	// Codex review discovery selects session metadata before admitting raw bytes.
	codexReview bool
	// dispatchOutput receives the count of provider output bytes read.
	dispatchOutput *stageprogress.Progress
}

// One shared capture (including native continuations) may retain 32 MiB,
// within the transport bound and unaffected by rotation or polling.
const diagnosticByteLimit = 32 << 20
const diagnosticFileLimit = 32    // concurrently pinned files, shared by all followers
const diagnosticSegmentLimit = 32 // bounded rotating identity state per scope
const diagnosticEntryLimit = 256

// diagnosticRecordScan bounds the backward scan for a record boundary when a
// capped copy is trimmed. It matches the evidence per-record buffer: only an
// absurd record longer than this could lack a newline in range, and such a
// record would be discarded downstream, so stopping at zero stays in the safe
// direction (with a recorded gap) instead of copying a fragment.
const diagnosticRecordScan = 4 << 20

// trimCopyToRecord shortens a budget-capped copy to end at the last newline
// within budget, so the retained bytes hold only complete records. It returns
// 0 when no newline is in range (or the budget is exhausted): the caller
// records the limit gap and stops the file, and withheld bytes are never
// charged against the shared budget.
func trimCopyToRecord(file *os.File, offset, budget int64) int64 {
	if budget <= 0 {
		return 0
	}
	scan := budget
	if scan > diagnosticRecordScan+1 {
		scan = diagnosticRecordScan + 1
	}
	tail := make([]byte, scan)
	// Require the full scan: a short read means the file shrank under the
	// scan, so offsets measured from a partial tail would overshoot past the
	// newline and retain a fragment.
	n, err := file.ReadAt(tail, offset+budget-scan)
	if err != nil && err != io.EOF {
		return 0
	}
	if int64(n) != scan {
		return 0
	}
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		return budget - scan + int64(i) + 1
	}
	return 0
}

var diagnosticStreamName = regexp.MustCompile(`^[a-z0-9-]+$`)

func fixedDiagnostic(path string) DiagnosticSource {
	return DiagnosticSource{Root: filepath.Dir(path), Path: filepath.Base(path), Stream: "diagnostic-1"}
}

type diagnosticFile struct {
	file     *os.File
	info     os.FileInfo
	offset   int64
	writer   io.Writer
	disabled bool
}
type diagnosticScope struct {
	codexMeta     codexSessionMeta
	codexHeader   []byte
	codexPending  map[string]bool
	source        DiagnosticSource
	root          *os.File
	dirs          map[string]*os.File
	files         []*diagnosticFile
	writers       map[string]io.Writer
	names         map[string]bool
	gap           func(string)
	directorySeen bool
	disabled      bool
}

// openDirectory walks every component from a pinned descriptor. In particular,
// O_NOFOLLOW on only the last component would not confine intermediate symlinks.
func openDiagnosticRoot(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, errors.New("invalid diagnostic root")
	}
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "/")
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		next, err := openDiagnosticAt(f, part, true)
		f.Close()
		if err != nil {
			return nil, err
		}
		f = next
	}
	return f, nil
}
func openDiagnosticAt(parent *os.File, name string, directory bool) (*os.File, error) {
	flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
	if directory {
		flags |= syscall.O_DIRECTORY
	}
	fd, err := unix.Openat(int(parent.Fd()), name, flags, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name)), nil
}
func (s *diagnosticScope) directory() (*os.File, error) {
	path := s.source.Path
	if s.source.Pattern == nil {
		path = filepath.Dir(path)
	}
	return s.directoryAt(path)
}

func (s *diagnosticScope) directoryAt(path string) (*os.File, error) {
	current := s.root
	prefix := ""
	if path == "." {
		return current, nil
	}
	for _, part := range strings.Split(path, "/") {
		prefix = filepath.Join(prefix, part)
		opened, err := openDiagnosticAt(current, part, true)
		if err != nil {
			return nil, err
		}
		if pinned := s.dirs[prefix]; pinned != nil {
			a, e1 := pinned.Stat()
			b, e2 := opened.Stat()
			opened.Close()
			if e1 != nil || e2 != nil || !os.SameFile(a, b) {
				return nil, errors.New("diagnostic directory replaced")
			}
			current = pinned
		} else {
			s.dirs[prefix] = opened
			current = opened
		}
	}
	return current, nil
}

// Named source groups declare numeric rename rotation explicitly, rather than
// guessing relationships between files. Without a group, a basename is its
// own logical stream; new active inodes still preserve that stream's state.
type diagnosticName struct {
	name, family string
	rank         uint64
}

func (s *diagnosticScope) orderedNames(names []string) ([]diagnosticName, error) {
	ordered := make([]diagnosticName, 0, len(names))
	for _, name := range names {
		item := diagnosticName{name: name, family: name}
		if s.source.Pattern != nil && s.source.Pattern.SubexpIndex("source") > 0 {
			match := s.source.Pattern.FindStringSubmatch(name)
			item.family = match[s.source.Pattern.SubexpIndex("source")]
			if item.family == "" || !strings.HasPrefix(name, item.family) {
				return nil, errors.New("invalid segment family")
			}
			suffix := strings.TrimPrefix(name, item.family)
			if suffix != "" {
				if !strings.HasPrefix(suffix, ".") {
					return nil, errors.New("invalid segment suffix")
				}
				var err error
				item.rank, err = strconv.ParseUint(suffix[1:], 10, 64)
				if err != nil || item.rank == 0 {
					return nil, errors.New("invalid segment index")
				}
			}
		}
		ordered = append(ordered, item)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].family != ordered[j].family {
			return ordered[i].family < ordered[j].family
		}
		return ordered[i].rank > ordered[j].rank
	})
	return ordered, nil
}

func (c *evidenceCapture) followDiagnostics(sources []DiagnosticSource) func() {
	if c == nil || len(sources) == 0 {
		return func() {}
	}
	c.mu.Lock()
	invocation := c.invocation
	c.mu.Unlock()

	scopes := c.openDiagnosticScopes(sources, invocation)
	scan := func(final bool) {
		for _, s := range scopes {
			c.scanDiagnosticScope(s, invocation, final)
		}
	}
	return followDiagnosticScans(scan, func() { c.closeDiagnosticScopes(scopes) })
}

// Both fixed sources and Codex's discovered date scopes share one lifecycle.
func followDiagnosticScans(scan func(bool), closeScopes func()) func() {
	scan(false)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer closeScopes()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				scan(false)
			case <-stop:
				scan(true)
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop); <-done }) }
}

func (c *evidenceCapture) openDiagnosticScopes(sources []DiagnosticSource, invocation int) []*diagnosticScope {
	scopes := make([]*diagnosticScope, 0, len(sources))
	for _, source := range sources {
		source := source
		gap := func(reason string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.addGap(EvidenceGap{Reason: reason, Stream: source.Stream, Invocation: invocation})
		}
		if len(scopes) >= diagnosticFileLimit {
			gap("native diagnostic source limit exceeded")
			break
		}
		if (source.AllowEmptyRecreation && (!source.Optional || source.Pattern != nil)) || source.Path == "" || filepath.IsAbs(source.Path) || filepath.Clean(source.Path) != source.Path || source.Path == ".." || strings.HasPrefix(source.Path, "../") || !diagnosticStreamName.MatchString(source.Stream) {
			gap("native diagnostic source declaration is invalid")
			continue
		}
		root, err := openDiagnosticRoot(source.Root)
		if err != nil {
			gap("native diagnostic root could not be opened safely")
			continue
		}
		scopes = append(scopes, &diagnosticScope{source: source, root: root, dirs: map[string]*os.File{}, names: map[string]bool{}, writers: map[string]io.Writer{}, gap: gap})
	}
	return scopes
}

func (c *evidenceCapture) scanDiagnosticScope(s *diagnosticScope, invocation int, final bool) {
	if !s.disabled {
		c.admitDiagnosticFiles(s, invocation)
	}
	// Drain pinned files even if their names were removed during native cleanup.
	for _, f := range s.files {
		if !f.disabled {
			c.drainDiagnosticFile(s, f)
		}
	}
	if final && s.source.codexReview {
		for _, pending := range s.codexPending {
			if pending {
				s.gap("native Codex session metadata incomplete")
			}
		}
	}
	if final && len(s.files) == 0 && !s.source.Optional {
		s.gap("native diagnostic source was not emitted")
	}
}

func (c *evidenceCapture) admitDiagnosticFiles(s *diagnosticScope, invocation int) {
	dir, err := s.directory()
	if err != nil {
		if os.IsNotExist(err) && s.directorySeen {
			s.gap("native diagnostic directory disappeared")
			s.disabled = true
		} else if !os.IsNotExist(err) {
			s.gap("native diagnostic directory changed or could not be opened safely")
			s.disabled = true
		}
		return
	}
	s.directorySeen = true
	names := c.diagnosticNames(s, dir)
	if s.disabled {
		return
	}
	ordered, orderErr := s.orderedNames(names)
	if orderErr != nil {
		s.gap("native diagnostic rotation segment naming is invalid")
		s.disabled = true
		return
	}
	for _, item := range ordered {
		if !c.admitDiagnosticFile(s, dir, item, invocation) {
			return
		}
	}
}

func (c *evidenceCapture) countDiagnosticEntry() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.diagnosticEntries++
	return c.diagnosticEntries <= diagnosticEntryLimit
}

func (c *evidenceCapture) diagnosticNames(s *diagnosticScope, dir *os.File) []string {
	if s.source.Pattern == nil {
		return []string{filepath.Base(s.source.Path)}
	}
	// ReadDir's position belongs to this pinned directory descriptor.
	if _, err := dir.Seek(0, io.SeekStart); err != nil {
		s.gap("native diagnostic directory rewind failed")
		s.disabled = true
	}
	entries, err := dir.ReadDir(diagnosticEntryLimit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		s.gap("native diagnostic directory read failed")
		s.disabled = true
	}
	if len(entries) > diagnosticEntryLimit {
		s.gap("native diagnostic directory entry limit exceeded")
		s.disabled = true
	}
	if s.disabled {
		return nil
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !s.names[name] {
			if !c.countDiagnosticEntry() {
				s.gap("native diagnostic cumulative directory entry limit exceeded")
				s.disabled = true
				return nil
			}
			s.names[name] = true
		}
		if s.source.Pattern.MatchString(name) {
			names = append(names, name)
		}
	}
	return names
}

// admitDiagnosticFile pins one listed file. It returns false when a limit
// stops admission for the rest of this scan.
func (c *evidenceCapture) admitDiagnosticFile(s *diagnosticScope, dir *os.File, item diagnosticName, invocation int) bool {
	f, err := openDiagnosticAt(dir, item.name, false)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		s.gap("native diagnostic file could not be opened safely")
		return true
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		s.gap("native diagnostic file is not a private regular file")
		return true
	}
	// Renaming preserves identity. A rotating alias must not
	// copy an already admitted inode, while a new active
	// inode is a distinct segment regardless of basename.
	for _, previous := range s.files {
		if os.SameFile(previous.info, info) {
			f.Close()
			return true
		}
	}
	if s.source.codexReview && !c.selectCodexSession(s, f, item.name) {
		f.Close()
		return true
	}
	if s.source.Pattern == nil && len(s.files) > 0 {
		previous := s.files[0]
		old, statErr := previous.file.Stat()
		if s.source.AllowEmptyRecreation && !previous.disabled && previous.offset == 0 && statErr == nil && old.Size() == 0 && old.Sys().(*syscall.Stat_t).Nlink == 0 {
			// Replace only a genuinely unlinked, unread empty
			// descriptor. Reuse its slot and redaction writer.
			previous.file.Close()
			previous.file, previous.info = f, info
		} else {
			s.gap("native diagnostic file was replaced")
			f.Close()
		}
		return true
	}
	if len(s.files) >= diagnosticSegmentLimit {
		f.Close()
		s.gap("native diagnostic rotating identity limit exceeded")
		s.disabled = true
		return false
	}
	c.mu.Lock()
	if c.diagnosticFiles >= diagnosticFileLimit {
		c.mu.Unlock()
		f.Close()
		s.gap("native diagnostic concurrent file limit exceeded")
		s.disabled = true
		return false
	}
	if s.source.codexReview {
		if int64(len(s.codexHeader)) > int64(diagnosticByteLimit)-c.diagnosticBytes {
			c.mu.Unlock()
			zero(s.codexHeader)
			s.codexHeader = nil
			f.Close()
			s.gap("native diagnostic cumulative byte limit exceeded")
			s.disabled = true
			return false
		}
		c.diagnosticBytes += int64(len(s.codexHeader))
	}
	c.diagnosticFiles++
	writer := s.writers[item.family]
	if writer == nil {
		stream := s.source.Stream
		if s.source.Pattern != nil {
			stream = fmt.Sprintf("%s-%d", stream, len(s.writers)+1)
		}
		if s.source.codexReview {
			stream = fmt.Sprintf("diagnostic-%d", c.diagnosticFiles)
		}
		writer = c.stream(stream)
		if s.source.codexReview {
			c.codex.sessions[stream] = &codexUsageSession{meta: s.codexMeta}
		}
		writer.(*evidenceStream).invocation = invocation
		s.writers[item.family] = writer
	}
	c.mu.Unlock()
	offset := int64(0)
	if s.source.codexReview {
		// Queue the freshly admitted header through ordinary redaction, once.
		// Probes are transient; only retained bytes spend the shared allowance.
		n, err := writer.Write(s.codexHeader)
		offset = int64(n)
		if err != nil || n != len(s.codexHeader) {
			s.gap("native Codex session metadata capture failed")
		}
		zero(s.codexHeader)
		s.codexHeader = nil
	}
	s.files = append(s.files, &diagnosticFile{file: f, info: info, writer: writer, offset: offset})
	return true
}

func (c *evidenceCapture) drainDiagnosticFile(s *diagnosticScope, f *diagnosticFile) {
	info, err := f.file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink > 1 {
		s.gap("native diagnostic file identity or read failed")
		f.disabled = true
		return
	}
	if info.Size() < f.offset {
		s.gap("native diagnostic file was truncated")
		f.disabled = true
		return
	}
	size := info.Size() - f.offset
	c.mu.Lock()
	remaining := int64(diagnosticByteLimit) - c.diagnosticBytes
	// Reserve the allowance up front so concurrent followers
	// cannot spend the same remaining budget twice. Whatever
	// is not copied below is refunded, so withheld bytes are
	// never charged against the shared budget.
	reserve := size
	if reserve > remaining {
		reserve = remaining
	}
	if reserve < 0 {
		reserve = 0
	}
	c.diagnosticBytes += reserve
	c.mu.Unlock()
	// A capped copy must end on a record boundary. Evidence
	// redaction screens complete records, so a cut mid-line
	// could retain an unscreenable secret prefix while the
	// capture is still marked incomplete.
	limited := size > remaining
	copySize := size
	if limited {
		copySize = trimCopyToRecord(f.file, f.offset, remaining)
	}
	var n int64
	if copySize > 0 {
		var err error
		n, err = io.Copy(f.writer, io.NewSectionReader(f.file, f.offset, copySize))
		f.offset += n
		if s.source.dispatchOutput != nil && n > 0 {
			s.source.dispatchOutput.AgentOutputBytes.Add(uint64(n))
		}
		if err != nil || n != copySize {
			s.gap("native diagnostic file read failed or was truncated")
			f.disabled = true
		}
	}
	if refund := reserve - n; refund != 0 {
		c.mu.Lock()
		c.diagnosticBytes -= refund
		c.mu.Unlock()
	}
	if limited {
		s.gap("native diagnostic cumulative byte limit exceeded")
		f.disabled = true
	}
}

func (c *evidenceCapture) closeDiagnosticScopes(scopes []*diagnosticScope) {
	for _, s := range scopes {
		zero(s.codexHeader)
		for _, f := range s.files {
			f.file.Close()
		}
		c.mu.Lock()
		c.diagnosticFiles -= len(s.files)
		c.mu.Unlock()
		for _, d := range s.dirs {
			d.Close()
		}
		s.root.Close()
	}
}

var sessionDatePart = []*regexp.Regexp{regexp.MustCompile(`^[0-9]{4}$`), regexp.MustCompile(`^[0-9]{2}$`), regexp.MustCompile(`^[0-9]{2}$`)}

// followSessions walks only provider-owned paths under pinned directories.
// Stop discovering on a gap, but always drain previously admitted scopes.
func (c *evidenceCapture) followSessions(home, base, provider string) func() {
	prefix := "native Muse session "
	openGap := prefix + "directory could not be opened safely"
	entryGap := prefix + "directory limit exceeded"
	sourceGap := prefix + "source limit exceeded"
	if provider == Codex {
		prefix = "native Codex session "
		openGap = prefix + "directory changed or could not be opened safely"
		entryGap = "native diagnostic cumulative directory entry limit exceeded"
		sourceGap = "native diagnostic source limit exceeded"
	}
	root, err := openDiagnosticRoot(home)
	gap := func(reason string) { c.mu.Lock(); defer c.mu.Unlock(); c.gap(reason) }
	if err != nil {
		gap(prefix + "root could not be opened safely")
		return func() {}
	}
	tree := &diagnosticScope{root: root, dirs: map[string]*os.File{}, gap: gap}
	var scopes []*diagnosticScope
	seen := map[string]bool{}
	disabled := false
	scan := func(final bool) {
		var visit func(string, int)
		visit = func(path string, depth int) {
			if disabled {
				return
			}
			dir, err := tree.directoryAt(path)
			if err != nil {
				if !os.IsNotExist(err) {
					gap(openGap)
					disabled = true
				}
				return
			}
			if _, err := dir.Seek(0, io.SeekStart); err != nil {
				gap(prefix + "directory rewind failed")
				disabled = true
				return
			}
			entries, err := dir.ReadDir(diagnosticEntryLimit + 1)
			if (err != nil && !errors.Is(err, io.EOF)) || len(entries) > diagnosticEntryLimit {
				gap(prefix + "directory entry limit or read failure")
				disabled = true
				return
			}
			if provider == Muse {
				// Keep admission before any unsafe sibling reproducible.
				sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			}
			for _, entry := range entries {
				name := entry.Name()
				next := filepath.Join(path, name)
				sessionFile := provider == Muse && depth >= 4 && name == "session.jsonl"
				if depth < len(sessionDatePart) {
					if !sessionDatePart[depth].MatchString(name) {
						continue
					}
				} else if !sessionFile && name != "subagent" && !codexThreadID.MatchString(name) {
					continue
				}
				// Codex scopes select rollouts in a day directory. Muse
				// scopes pin individual files below a thread directory.
				day := provider == Codex && depth == len(sessionDatePart)-1
				first := !seen[next]
				if first {
					seen[next] = true
					if !sessionFile && (!c.countDiagnosticEntry() || depth >= 12) {
						gap(entryGap)
						disabled = true
						return
					}
				}
				if !day && !sessionFile {
					visit(next, depth+1)
					if disabled {
						return
					}
					continue
				}
				if !first {
					continue
				}
				if len(scopes) >= diagnosticFileLimit {
					gap(sourceGap)
					disabled = true
					return
				}
				src := DiagnosticSource{Root: home, Path: next}
				if day {
					src.Stream, src.Pattern, src.Optional, src.codexReview = "diagnostic", codexRolloutName, true, true
				} else {
					src.Stream = fmt.Sprintf("muse-session-%d", len(scopes)+1)
				}
				scopes = append(scopes, c.openDiagnosticScopes([]DiagnosticSource{src}, 0)...)
			}
		}
		visit(base, 0)
		for _, s := range scopes {
			c.scanDiagnosticScope(s, 0, final)
		}
	}
	return followDiagnosticScans(scan, func() {
		c.closeDiagnosticScopes(scopes)
		for _, d := range tree.dirs {
			d.Close()
		}
		root.Close()
	})
}
