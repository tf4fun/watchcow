// Package eventlog keeps a bounded, optionally persisted record of what
// WatchCow is doing: Docker events, dashboard operations and its own messages.
package eventlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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
	// DefaultCapacity is the number of entries kept in memory.
	DefaultCapacity = 2000
	// defaultMaxFileBytes is the size at which the persisted file is rotated.
	defaultMaxFileBytes = 2 << 20

	// Limits that keep a single entry (and thus a persisted line) small.
	maxMessageBytes   = 2048
	maxAttrValueBytes = 512
	maxAttrs          = 32

	// RepeatWindow is how long identical app messages are folded into the
	// first occurrence instead of being stored (and written to disk) again.
	// Periodic retries, e.g. the 15s reconciler, would otherwise flood the
	// log and keep the NAS disks awake.
	RepeatWindow = time.Hour
	// maxRepeatKeys bounds the repeat-detection index.
	maxRepeatKeys = 512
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

	// Repeat is the number of identical messages folded into this entry
	// after it was recorded, LastTime the time of the newest one. They are
	// kept in memory only.
	Repeat   int       `json:"-"`
	LastTime time.Time `json:"-"`
}

// Query selects entries from the store.
type Query struct {
	Category string // empty = all categories
	MinLevel string // empty = all levels
	Search   string // case-insensitive substring over message and attributes
	Limit    int    // maximum entries returned (newest first); 0 = no limit
}

type repeatState struct {
	id    uint64    // entry the repeats are folded into
	first time.Time // when that entry was recorded
}

// Store is a concurrency-safe ring buffer of entries.
type Store struct {
	mu     sync.Mutex
	buf    []Entry // ring storage, len(buf) == capacity
	head   int     // index of the oldest entry
	size   int     // number of entries in buf
	nextID uint64

	repeats map[string]repeatState

	path     string
	file     *os.File
	fileSize int64
	maxBytes int64
}

// NewStore creates a store holding up to capacity entries. If path is not
// empty, entries are appended to it as JSON lines and restored on startup.
func NewStore(capacity int, path string) *Store {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	s := &Store{
		buf:      make([]Entry, capacity),
		nextID:   1,
		repeats:  make(map[string]repeatState),
		path:     path,
		maxBytes: defaultMaxFileBytes,
	}
	if path != "" {
		s.restore()
		s.openFile()
	}
	return s
}

// Add records an entry, assigning its ID and (when unset) timestamp.
//
// An app message identical to one recorded less than RepeatWindow ago is not
// stored again; the earlier entry's Repeat counter is increased instead and
// that entry is returned.
func (s *Store) Add(e Entry) Entry {
	normalize(&e)

	s.mu.Lock()
	defer s.mu.Unlock()

	if e.Category == CategoryApp {
		key := signature(e)
		if st, ok := s.repeats[key]; ok && e.Time.Sub(st.first) < RepeatWindow {
			if prev := s.findByID(st.id); prev != nil {
				prev.Repeat++
				prev.LastTime = e.Time
				return *prev
			}
		}
		s.pruneRepeats(e.Time)
		s.repeats[key] = repeatState{id: s.nextID, first: e.Time}
	}

	e.ID = s.nextID
	s.nextID++
	s.push(e)
	s.persist(e)
	return e
}

// Query returns matching entries, newest first, plus the number of matches
// before Limit was applied.
func (s *Store) Query(q Query) ([]Entry, int) {
	minRank := levelRank(q.MinLevel)
	search := strings.ToLower(strings.TrimSpace(q.Search))

	s.mu.Lock()
	defer s.mu.Unlock()

	var result []Entry
	total := 0
	for i := s.size - 1; i >= 0; i-- {
		e := s.at(i)
		if q.Category != "" && e.Category != q.Category {
			continue
		}
		if q.MinLevel != "" && levelRank(e.Level) < minRank {
			continue
		}
		if search != "" && !matches(e, search) {
			continue
		}
		total++
		if q.Limit <= 0 || len(result) < q.Limit {
			result = append(result, *e)
		}
	}
	return result, total
}

// Close closes the persisted file. Entries added afterwards are kept in
// memory only.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// --- ring buffer -----------------------------------------------------------

// at returns the i-th oldest entry (0 <= i < size).
func (s *Store) at(i int) *Entry {
	return &s.buf[(s.head+i)%len(s.buf)]
}

// push appends an entry, overwriting the oldest one when full.
func (s *Store) push(e Entry) {
	if s.size < len(s.buf) {
		s.buf[(s.head+s.size)%len(s.buf)] = e
		s.size++
		return
	}
	s.buf[s.head] = e
	s.head = (s.head + 1) % len(s.buf)
}

// findByID returns the buffered entry with the given ID, or nil when it has
// been evicted. IDs increase from oldest to newest.
func (s *Store) findByID(id uint64) *Entry {
	i := sort.Search(s.size, func(i int) bool { return s.at(i).ID >= id })
	if i < s.size && s.at(i).ID == id {
		return s.at(i)
	}
	return nil
}

func (s *Store) pruneRepeats(now time.Time) {
	if len(s.repeats) < maxRepeatKeys {
		return
	}
	for key, st := range s.repeats {
		if now.Sub(st.first) >= RepeatWindow || s.findByID(st.id) == nil {
			delete(s.repeats, key)
		}
	}
	if len(s.repeats) >= maxRepeatKeys {
		// Still full of fresh keys: start over rather than grow unbounded.
		clear(s.repeats)
	}
}

// --- helpers ---------------------------------------------------------------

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

func signature(e Entry) string {
	var b strings.Builder
	b.WriteString(e.Level)
	b.WriteByte(0)
	b.WriteString(e.Category)
	b.WriteByte(0)
	b.WriteString(e.Message)
	for _, a := range e.Attrs {
		b.WriteByte(0)
		b.WriteString(a.Key)
		b.WriteByte('=')
		b.WriteString(a.Value)
	}
	return b.String()
}

func matches(e *Entry, search string) bool {
	if strings.Contains(strings.ToLower(e.Message), search) {
		return true
	}
	for _, a := range e.Attrs {
		if strings.Contains(strings.ToLower(a.Key+"="+a.Value), search) {
			return true
		}
	}
	return false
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

// --- persistence -----------------------------------------------------------

func (s *Store) openFile() {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: cannot create directory: %v\n", err)
		return
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: cannot open %s: %v\n", s.path, err)
		return
	}
	if info, err := f.Stat(); err == nil {
		s.fileSize = info.Size()
	}
	// A crash can leave a partial last line; terminate it so the next entry
	// starts on its own line instead of being glued to the broken one.
	if s.fileSize > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, s.fileSize-1); err == nil && last[0] != '\n' {
			if n, err := f.Write([]byte{'\n'}); err == nil {
				s.fileSize += int64(n)
			}
		}
	}
	s.file = f
}

// persist appends one entry; it never logs through slog to avoid recursion.
func (s *Store) persist(e Entry) {
	if s.file == nil {
		return
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	line = append(line, '\n')
	n, err := s.file.Write(line)
	s.fileSize += int64(n)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: write failed: %v\n", err)
		return
	}
	if s.fileSize >= s.maxBytes {
		s.rotate()
	}
}

func (s *Store) rotate() {
	s.file.Close()
	s.file = nil
	if err := os.Rename(s.path, s.path+".1"); err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: rotate failed: %v\n", err)
	}
	s.fileSize = 0
	s.openFile()
}

// restore loads the most recent entries from the rotated and current files.
// Unreadable lines are skipped; reading never stops early on a long line.
func (s *Store) restore() {
	for _, p := range []string{s.path + ".1", s.path} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		r := bufio.NewReader(f)
		for {
			line, err := r.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 {
				s.restoreLine(line)
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					fmt.Fprintf(os.Stderr, "eventlog: reading %s: %v\n", p, err)
				}
				break
			}
		}
		f.Close()
	}
}

func (s *Store) restoreLine(line []byte) {
	var e Entry
	if json.Unmarshal(line, &e) != nil || e.ID == 0 {
		return
	}
	// Keep IDs strictly increasing so lookups by ID stay valid.
	if e.ID < s.nextID {
		return
	}
	normalize(&e)
	s.nextID = e.ID + 1
	s.push(e)
}
