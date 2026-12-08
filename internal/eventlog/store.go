// Package eventlog keeps a bounded, optionally persisted record of what
// WatchCow is doing: Docker events, dashboard operations and its own messages.
package eventlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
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
	// maxFileBytes is the size at which the persisted file is rotated.
	maxFileBytes = 2 << 20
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

// Query selects entries from the store.
type Query struct {
	Category string // empty = all categories
	MinLevel string // empty = all levels
	Search   string // case-insensitive substring over message and attributes
	AfterID  uint64 // only entries with a greater ID
	Limit    int    // maximum entries returned (newest first); 0 = no limit
}

// Store is a concurrency-safe ring buffer of entries.
type Store struct {
	mu      sync.Mutex
	entries []Entry // oldest first
	cap     int
	nextID  uint64

	path     string
	file     *os.File
	fileSize int64
}

// NewStore creates a store holding up to capacity entries. If path is not
// empty, entries are appended to it as JSON lines and restored on startup.
func NewStore(capacity int, path string) *Store {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	s := &Store{cap: capacity, nextID: 1, path: path}
	if path != "" {
		s.restore()
		s.openFile()
	}
	return s
}

// Add records an entry, assigning its ID and (when unset) timestamp.
func (s *Store) Add(e Entry) Entry {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if e.Level == "" {
		e.Level = LevelInfo
	}
	if e.Category == "" {
		e.Category = CategoryApp
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	e.ID = s.nextID
	s.nextID++
	s.append(e)
	s.persist(e)
	return e
}

func (s *Store) append(e Entry) {
	if len(s.entries) >= s.cap {
		// Drop the oldest entries; copy so the backing array does not grow.
		drop := len(s.entries) - s.cap + 1
		s.entries = append(s.entries[:0], s.entries[drop:]...)
	}
	s.entries = append(s.entries, e)
}

// LastID returns the ID of the newest entry, or 0 when empty.
func (s *Store) LastID() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextID - 1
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
	for i := len(s.entries) - 1; i >= 0; i-- {
		e := s.entries[i]
		if e.ID <= q.AfterID {
			break
		}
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
			result = append(result, e)
		}
	}
	return result, total
}

// Counts returns the number of buffered entries per category.
func (s *Store) Counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[string]int)
	for _, e := range s.entries {
		counts[e.Category]++
	}
	return counts
}

// Close flushes and closes the persisted file.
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

func matches(e Entry, search string) bool {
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
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "eventlog: cannot open %s: %v\n", s.path, err)
		return
	}
	if info, err := f.Stat(); err == nil {
		s.fileSize = info.Size()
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
	if s.fileSize >= maxFileBytes {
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
func (s *Store) restore() {
	for _, p := range []string{s.path + ".1", s.path} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for scanner.Scan() {
			var e Entry
			if json.Unmarshal(scanner.Bytes(), &e) != nil || e.ID == 0 {
				continue
			}
			if e.ID >= s.nextID {
				s.nextID = e.ID + 1
			}
			s.append(e)
		}
		f.Close()
	}
}
