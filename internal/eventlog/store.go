// Package eventlog keeps a persisted record of what WatchCow is doing:
// Docker events, dashboard operations and its own messages.
//
// Entries are appended as JSON lines to segment files in a directory. A new
// segment starts every day and whenever the current one reaches
// segmentMaxBytes; segments older than RetentionAge are deleted, and the
// oldest ones go when all of them together exceed MaxTotalBytes. Nothing is
// kept in memory: queries read the segments, which is cheap at this size.
package eventlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Categories of log entries.
const (
	CategoryApp    = "app"    // WatchCow's own messages
	CategoryDocker = "docker" // Docker daemon events
	CategoryWeb    = "web"    // Dashboard page operations
)

// Levels, ordered by severity.
const (
	LevelDebug = "DEBUG"
	LevelInfo  = "INFO"
	LevelWarn  = "WARN"
	LevelError = "ERROR"
)

const (
	// RetentionAge is how long entries are kept.
	RetentionAge = 7 * 24 * time.Hour
	// MaxTotalBytes caps the size of all segments together.
	MaxTotalBytes = 4 << 20
	// segmentMaxBytes is the size at which a new segment is started. Small
	// segments let the size cap drop old entries in small steps.
	segmentMaxBytes = 512 << 10

	// Limits that keep a single entry (and thus a persisted line) small.
	maxMessageBytes   = 2048
	maxAttrValueBytes = 512
	maxAttrs          = 32
)

const (
	segmentPrefix = "events-"
	segmentSuffix = ".jsonl"
)

// Attr is a key/value detail attached to an entry.
type Attr struct {
	Key   string `json:"k"`
	Value string `json:"v"`
}

// Entry is one log record.
type Entry struct {
	ID       uint64    `json:"id"`
	Time     time.Time `json:"time"`
	Level    string    `json:"level"`
	Category string    `json:"category"`
	Message  string    `json:"msg"`
	Attrs    []Attr    `json:"attrs,omitempty"`
}

// Store appends entries to segment files and answers queries from them.
// With an empty directory it keeps the lines in memory instead, which is
// meant for tests and as a fallback when the directory cannot be used.
type Store struct {
	mu     sync.Mutex
	dir    string
	nextID uint64

	active     *os.File
	activeSize int64
	activeDay  string // local date of the entries in the active segment

	memLines [][]byte // memory mode only
	memBytes int64

	// Overridable in tests.
	now        func() time.Time
	retention  time.Duration
	maxTotal   int64
	maxSegment int64
}

// NewStore opens the log in dir, creating it if needed. Files listed in
// legacy (the single-file log of earlier versions) are moved into dir as
// segments first, so their entries stay visible and their IDs are continued.
func NewStore(dir string, legacy ...string) *Store {
	s := &Store{
		dir:        dir,
		nextID:     1,
		now:        time.Now,
		retention:  RetentionAge,
		maxTotal:   MaxTotalBytes,
		maxSegment: segmentMaxBytes,
	}
	if dir == "" {
		return s
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: cannot create %s, keeping the log in memory: %v\n", dir, err)
		s.dir = ""
		return s
	}
	for _, path := range legacy {
		s.importLegacy(path)
	}
	s.nextID = s.lastID() + 1
	s.prune(s.now())
	s.reopenActive()
	return s
}

// Add records an entry, assigning its ID and (when unset) timestamp.
func (s *Store) Add(e Entry) Entry {
	normalize(&e)

	s.mu.Lock()
	defer s.mu.Unlock()

	e.ID = s.nextID
	s.nextID++
	line, err := json.Marshal(e)
	if err != nil {
		return e
	}
	line = append(line, '\n')
	if s.dir == "" {
		s.addMemory(line)
	} else {
		s.write(e, line)
	}
	return e
}

// Close closes the active segment. Entries added afterwards start a new one.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeActive()
}

// --- writing ----------------------------------------------------------------

// write appends one line; it never logs through slog to avoid recursion.
func (s *Store) write(e Entry, line []byte) {
	day := e.Time.Local().Format(time.DateOnly)
	if s.active != nil && (day != s.activeDay || (s.activeSize > 0 && s.activeSize+int64(len(line)) > s.maxSegment)) {
		s.closeActive()
	}
	if s.active == nil {
		if !s.openSegment(e.ID, day) {
			return
		}
		s.prune(e.Time)
	}
	n, err := s.active.Write(line)
	s.activeSize += int64(n)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: write failed: %v\n", err)
	}
}

func (s *Store) openSegment(firstID uint64, day string) bool {
	path := filepath.Join(s.dir, segmentName(firstID))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: cannot open %s: %v\n", path, err)
		return false
	}
	s.active, s.activeSize, s.activeDay = f, 0, day
	if info, err := f.Stat(); err == nil {
		s.activeSize = info.Size()
	}
	return true
}

// reopenActive continues the newest segment after a restart when it is from
// today and not full, so restarts do not leave many small files behind.
func (s *Store) reopenActive() {
	segs := s.segments()
	if len(segs) == 0 {
		return
	}
	last := segs[len(segs)-1]
	info, err := os.Stat(last.path)
	today := s.now().Local().Format(time.DateOnly)
	if err != nil || info.Size() >= s.maxSegment || info.ModTime().Local().Format(time.DateOnly) != today {
		return
	}
	f, err := os.OpenFile(last.path, os.O_APPEND|os.O_RDWR, 0o644)
	if err != nil {
		return
	}
	size := info.Size()
	// A crash can leave a partial last line; terminate it so the next entry
	// starts on its own line instead of being glued to the broken one.
	if size > 0 {
		b := make([]byte, 1)
		if _, err := f.ReadAt(b, size-1); err == nil && b[0] != '\n' {
			if n, err := f.Write([]byte{'\n'}); err == nil {
				size += int64(n)
			}
		}
	}
	s.active, s.activeSize, s.activeDay = f, size, today
}

func (s *Store) closeActive() error {
	if s.active == nil {
		return nil
	}
	err := s.active.Close()
	s.active = nil
	return err
}

// prune deletes segments past the retention age and then the oldest ones
// while all segments together exceed the size cap. The active segment is
// never deleted.
func (s *Store) prune(now time.Time) {
	segs := s.segments()
	activeName := ""
	if s.active != nil {
		activeName = filepath.Base(s.active.Name())
	}
	type sized struct {
		segment
		size int64
	}
	var keep []sized
	var total int64
	cutoff := now.Add(-s.retention)
	for _, seg := range segs {
		info, err := os.Stat(seg.path)
		if err != nil {
			continue
		}
		// A segment's modification time is that of its newest entry.
		if seg.name != activeName && info.ModTime().Before(cutoff) {
			os.Remove(seg.path)
			continue
		}
		keep = append(keep, sized{seg, info.Size()})
		total += info.Size()
	}
	for i := 0; total > s.maxTotal && i < len(keep); i++ {
		if keep[i].name == activeName {
			continue
		}
		if os.Remove(keep[i].path) == nil {
			total -= keep[i].size
		}
	}
}

func (s *Store) addMemory(line []byte) {
	s.memLines = append(s.memLines, line)
	s.memBytes += int64(len(line))
	drop := 0
	for s.memBytes > s.maxTotal && drop < len(s.memLines)-1 {
		s.memBytes -= int64(len(s.memLines[drop]))
		drop++
	}
	if drop > 0 {
		s.memLines = append([][]byte(nil), s.memLines[drop:]...)
	}
}

// --- segments ---------------------------------------------------------------

type segment struct {
	name    string
	path    string
	firstID uint64
}

func segmentName(firstID uint64) string {
	return fmt.Sprintf("%s%012d%s", segmentPrefix, firstID, segmentSuffix)
}

// segments lists the segment files, oldest first.
func (s *Store) segments() []segment {
	if s.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	var segs []segment
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || !strings.HasPrefix(name, segmentPrefix) || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, segmentPrefix), segmentSuffix), 10, 64)
		if err != nil {
			continue
		}
		segs = append(segs, segment{name: name, path: filepath.Join(s.dir, name), firstID: id})
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].firstID < segs[j].firstID })
	return segs
}

// lastID returns the highest entry ID on disk, or 0.
func (s *Store) lastID() uint64 {
	segs := s.segments()
	for i := len(segs) - 1; i >= 0; i-- {
		data, err := os.ReadFile(segs[i].path)
		if err != nil {
			continue
		}
		var last uint64
		forEachLine(data, func(line []byte) {
			// A line cut short by a crash still starts with its id; ignore it.
			if id := lineID(line); id > last && json.Valid(line) {
				last = id
			}
		})
		if last > 0 {
			return last
		}
	}
	return 0
}

// importLegacy moves a log file of an earlier version into the directory,
// named after its first entry. Files that hold no entry are removed.
func (s *Store) importLegacy(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "eventlog: reading %s: %v\n", path, err)
		}
		return
	}
	var first uint64
	forEachLine(data, func(line []byte) {
		if id := lineID(line); id > 0 && (first == 0 || id < first) && json.Valid(line) {
			first = id
		}
	})
	if first == 0 {
		os.Remove(path)
		return
	}
	target := filepath.Join(s.dir, segmentName(first))
	if _, err := os.Stat(target); err == nil {
		os.Remove(path) // imported before; the old copy is stale
		return
	}
	if err := os.Rename(path, target); err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: moving %s into %s: %v\n", path, s.dir, err)
		return
	}
}

func forEachLine(data []byte, fn func(line []byte)) {
	forEachLineUntil(data, func(line []byte) bool {
		fn(line)
		return false
	})
}

// forEachLineUntil calls fn for each non-empty line until it returns true.
func forEachLineUntil(data []byte, fn func(line []byte) bool) {
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		if line = bytes.TrimSpace(line); len(line) > 0 && fn(line) {
			return
		}
	}
}

// lineID reads the ID of a persisted entry without decoding the rest. The
// encoder always writes the id field first.
func lineID(line []byte) uint64 {
	rest, ok := bytes.CutPrefix(line, []byte(`{"id":`))
	if !ok {
		return 0
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	id, err := strconv.ParseUint(string(rest[:end]), 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// --- helpers ----------------------------------------------------------------

func normalize(e *Entry) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if e.Level == "" {
		e.Level = LevelInfo
	}
	if e.Category == "" {
		e.Category = CategoryApp
	}
	e.Message = TruncateString(e.Message, maxMessageBytes)
	if len(e.Attrs) > maxAttrs {
		e.Attrs = e.Attrs[:maxAttrs]
	}
	if len(e.Attrs) > 0 {
		attrs := make([]Attr, len(e.Attrs))
		for i, a := range e.Attrs {
			attrs[i] = Attr{
				Key:   TruncateString(a.Key, maxAttrValueBytes),
				Value: TruncateString(a.Value, maxAttrValueBytes),
			}
		}
		e.Attrs = attrs
	}
}

// TruncateString shortens s to at most max bytes without splitting a UTF-8
// character, appending "…" when something was cut.
func TruncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func levelRank(level string) int {
	switch strings.ToUpper(level) {
	case LevelDebug:
		return 0
	case LevelInfo:
		return 1
	case LevelWarn:
		return 2
	case LevelError:
		return 3
	default:
		return 0
	}
}
