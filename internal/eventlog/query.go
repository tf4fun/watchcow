package eventlog

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"time"
	"unicode"
)

// Query selects a page of entries.
//
// Pages are addressed by entry ID so that they stay put while new entries
// arrive: Before selects the newest matches older than that ID, After the
// oldest matches newer than it. With neither set the newest page is returned.
type Query struct {
	Category string // empty = all categories
	MinLevel string // empty = all levels
	Search   string // case-insensitive substring over message and attributes
	Before   uint64
	After    uint64
	Limit    int // page size; 0 = everything
}

// Page is the result of a query.
type Page struct {
	Entries []Entry // newest first
	Total   int     // matches within the retention period
	Offset  int     // matches newer than the first entry of the page
	Newer   bool    // matches newer than this page exist
	Older   bool    // matches older than this page exist
}

// Query reads the matching entries from the segments. It does not hold the
// write lock while reading, so logging is never blocked by the log page.
//
// Only the entries that end up on the page are decoded in full; the others
// are counted from cheap checks on the raw line, which keeps a query over a
// full log fast on a NAS CPU.
func (s *Store) Query(q Query) Page {
	m := newMatcher(q, s.now().Add(-s.retention))
	var (
		window   []candidate // matches selected for the page, oldest first
		total    int
		newer    int // matches after the page
		olderCnt int // matches before the page
	)
	s.scan(m.cutoff, func(line []byte, fresh bool) {
		c, ok := m.check(line, fresh)
		if !ok {
			return
		}
		total++
		if q.After > 0 {
			switch {
			case c.id <= q.After:
				olderCnt++
			case q.Limit <= 0 || len(window) < q.Limit:
				window = append(window, c)
			default:
				newer++
			}
			return
		}
		if q.Before > 0 && c.id >= q.Before {
			newer++
			return
		}
		window = append(window, c)
		if q.Limit > 0 && len(window) > q.Limit {
			window = window[1:]
			olderCnt++
		}
	})

	page := Page{Total: total, Offset: newer, Newer: newer > 0, Older: olderCnt > 0}
	page.Entries = make([]Entry, 0, len(window))
	for i := len(window) - 1; i >= 0; i-- {
		c := window[i]
		if c.entry == nil {
			e, ok := decode(c.line)
			if !ok {
				page.Total-- // a line damaged in a way the cheap checks missed
				continue
			}
			c.entry = &e
		}
		page.Entries = append(page.Entries, *c.entry)
	}
	return page
}

// scan calls fn for every stored line, oldest first. fresh tells whether the
// whole segment is newer than cutoff, so per-line age checks can be skipped.
func (s *Store) scan(cutoff time.Time, fn func(line []byte, fresh bool)) {
	s.mu.Lock()
	if s.dir == "" {
		lines := s.memLines
		s.mu.Unlock()
		for _, line := range lines {
			fn(bytes.TrimSpace(line), false)
		}
		return
	}
	s.mu.Unlock()

	for _, seg := range s.segments() {
		data, err := os.ReadFile(seg.path)
		if err != nil {
			// Usually pruned while we were listing; nothing to show from it.
			continue
		}
		fresh := false
		if first, ok := firstLineTime(data); ok && !first.Before(cutoff) {
			fresh = true
		}
		forEachLine(data, func(line []byte) { fn(line, fresh) })
	}
}

// candidate is a matching line; entry is set when matching had to decode it.
type candidate struct {
	id    uint64
	line  []byte
	entry *Entry
}

type matcher struct {
	q        Query
	cutoff   time.Time
	category []byte   // raw JSON fragment every matching line contains
	levels   [][]byte // raw JSON fragments of the accepted levels
	search   string   // lower-cased search term
	rawTerms [][]byte // parts of the term every matching raw line contains
	fold     bool     // rawTerms are compared ASCII case-insensitively
}

func newMatcher(q Query, cutoff time.Time) *matcher {
	m := &matcher{q: q, cutoff: cutoff}
	// Field names and values written by the encoder appear with plain
	// quotes; the same text inside a message or attribute would have its
	// quotes escaped, so these fragments identify the fields exactly.
	if q.Category != "" {
		m.category = []byte(`"category":"` + q.Category + `"`)
	}
	if q.MinLevel != "" {
		min := levelRank(q.MinLevel)
		for _, level := range []string{LevelDebug, LevelInfo, LevelWarn, LevelError} {
			if levelRank(level) >= min {
				m.levels = append(m.levels, []byte(`"level":"`+level+`"`))
			}
		}
	}
	m.search = strings.ToLower(strings.TrimSpace(q.Search))
	// Text without characters that JSON escapes appears verbatim in the raw
	// line, so lines lacking it can be skipped before decoding. The attribute
	// match joins key and value with "=", so a term is split there: each part
	// lies within the key, the value or the message.
	if m.search != "" && !strings.ContainsAny(m.search, "\"\\<>&\u2028\u2029") && !hasControl(m.search) {
		for part := range strings.SplitSeq(m.search, "=") {
			if part != "" {
				m.rawTerms = append(m.rawTerms, []byte(part))
			}
		}
		// strings.ToLower also folds non-ASCII letters; only terms whose
		// letters are all ASCII can be compared without lower-casing lines.
		m.fold = !hasCasedNonASCII(m.search)
	}
	return m
}

// check reports whether a line matches the query, decoding it only when the
// search term has to be checked against the message and attributes.
func (m *matcher) check(line []byte, fresh bool) (candidate, bool) {
	if m.category != nil && !bytes.Contains(line, m.category) {
		return candidate{}, false
	}
	if m.levels != nil && !containsAny(line, m.levels) {
		return candidate{}, false
	}
	if m.rawTerms != nil && !m.rawContains(line) {
		return candidate{}, false
	}
	if m.search != "" {
		e, ok := decode(line)
		if !ok || e.Time.Before(m.cutoff) || !matches(&e, m.search) {
			return candidate{}, false
		}
		return candidate{id: e.ID, line: line, entry: &e}, true
	}
	id := lineID(line)
	if id == 0 || line[len(line)-1] != '}' {
		return candidate{}, false
	}
	if !fresh {
		t, ok := lineTime(line)
		if !ok || t.Before(m.cutoff) {
			return candidate{}, false
		}
	}
	return candidate{id: id, line: line}, true
}

func decode(line []byte) (Entry, bool) {
	var e Entry
	if json.Unmarshal(line, &e) != nil || e.ID == 0 {
		return Entry{}, false
	}
	normalize(&e)
	return e, true
}

// lineTime reads the time field of a persisted entry without decoding the
// rest; the encoder writes it right after the id.
func lineTime(line []byte) (time.Time, bool) {
	_, rest, ok := bytes.Cut(line, []byte(`,"time":"`))
	if !ok {
		return time.Time{}, false
	}
	end := bytes.IndexByte(rest, '"')
	if end < 0 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, string(rest[:end]))
	return t, err == nil
}

func firstLineTime(data []byte) (time.Time, bool) {
	var t time.Time
	found := false
	forEachLineUntil(data, func(line []byte) bool {
		t, found = lineTime(line)
		return found
	})
	return t, found
}

func (m *matcher) rawContains(line []byte) bool {
	if !m.fold {
		line = bytes.ToLower(line)
	}
	for _, term := range m.rawTerms {
		if m.fold && !containsFoldASCII(line, term) || !m.fold && !bytes.Contains(line, term) {
			return false
		}
	}
	return true
}

// containsFoldASCII reports whether s contains the lower-case term, ignoring
// the case of ASCII letters in s.
func containsFoldASCII(s, term []byte) bool {
	if len(term) == 0 {
		return true
	}
	first := term[0]
	upper := first
	if 'a' <= first && first <= 'z' {
		upper -= 'a' - 'A'
	}
	for i := 0; i+len(term) <= len(s); {
		j := indexEither(s[i:len(s)-len(term)+1], first, upper)
		if j < 0 {
			return false
		}
		i += j
		if equalFoldASCII(s[i:i+len(term)], term) {
			return true
		}
		i++
	}
	return false
}

func indexEither(s []byte, a, b byte) int {
	i := bytes.IndexByte(s, a)
	if a == b {
		return i
	}
	if j := bytes.IndexByte(s, b); j >= 0 && (i < 0 || j < i) {
		return j
	}
	return i
}

func equalFoldASCII(s, lowerTerm []byte) bool {
	for i, c := range s {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerTerm[i] {
			return false
		}
	}
	return true
}

func hasCasedNonASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII && (unicode.ToUpper(r) != r || unicode.ToLower(r) != r) {
			return true
		}
	}
	return false
}

func containsAny(line []byte, fragments [][]byte) bool {
	for _, f := range fragments {
		if bytes.Contains(line, f) {
			return true
		}
	}
	return false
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

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
