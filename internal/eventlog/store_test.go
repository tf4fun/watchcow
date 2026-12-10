package eventlog

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func ids(entries []Entry) []uint64 {
	out := make([]uint64, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	return out
}

func TestQueryFilters(t *testing.T) {
	s := NewStore("")
	s.Add(Entry{Category: CategoryDocker, Level: LevelInfo, Message: "容器已启动", Attrs: []Attr{{"container", "nginx"}}})
	s.Add(Entry{Category: CategoryWeb, Level: LevelWarn, Message: "bad <request>"})
	s.Add(Entry{Category: CategoryApp, Level: LevelError, Message: "BOOM"})
	s.Add(Entry{Category: CategoryApp, Level: LevelDebug, Message: "Éclair", Attrs: []Attr{{"Mode", "Fast"}}})

	for name, test := range map[string]struct {
		q    Query
		want int
	}{
		"category":              {Query{Category: CategoryDocker}, 1},
		"level":                 {Query{MinLevel: LevelWarn}, 2},
		"search ignores case":   {Query{Search: "NGINX"}, 1},
		"search upper in log":   {Query{Search: "boom"}, 1},
		"search mixed case":     {Query{Search: "BaD"}, 1},
		"search non-ascii case": {Query{Search: "éclair"}, 1},
		"search chinese":        {Query{Search: "已启动"}, 1},
		"search key=value":      {Query{Search: "container=ngi"}, 1},
		"search key=value case": {Query{Search: "mode=fast"}, 1},
		"search across fields":  {Query{Search: "container=start"}, 0},
		"search escaped":        {Query{Search: "<request>"}, 1},
		"search no match":       {Query{Search: "absent"}, 0},
		"combined":              {Query{Category: CategoryWeb, Search: "nginx"}, 0},
	} {
		if got := s.Query(test.q); got.Total != test.want || len(got.Entries) != test.want {
			t.Errorf("%s: total=%d entries=%d, want %d", name, got.Total, len(got.Entries), test.want)
		}
	}
}

func TestQueryPagesByID(t *testing.T) {
	s := NewStore("")
	for i := 0; i < 25; i++ {
		s.Add(Entry{Message: fmt.Sprintf("entry %d", i+1)})
	}
	check := func(name string, q Query, first, last uint64, offset int, newer, older bool) {
		t.Helper()
		q.Limit = 10
		p := s.Query(q)
		got := ids(p.Entries)
		if len(got) == 0 || got[0] != first || got[len(got)-1] != last || p.Total != 25 || p.Offset != offset || p.Newer != newer || p.Older != older {
			t.Errorf("%s: ids=%v total=%d offset=%d newer=%v older=%v", name, got, p.Total, p.Offset, p.Newer, p.Older)
		}
	}
	check("newest", Query{}, 25, 16, 0, false, true)
	check("older", Query{Before: 16}, 15, 6, 10, true, true)
	check("oldest", Query{Before: 6}, 5, 1, 20, true, false)
	check("newer than 5", Query{After: 5}, 15, 6, 10, true, true)
	check("newer than 15", Query{After: 15}, 25, 16, 0, false, true)
}

func TestIdenticalMessagesAreAllRecorded(t *testing.T) {
	s := NewStore("")
	first := s.Add(Entry{Level: LevelInfo, Message: "正在安装 fnOS 应用", Attrs: []Attr{{"app", "a"}}})
	second := s.Add(Entry{Level: LevelInfo, Message: "正在安装 fnOS 应用", Attrs: []Attr{{"app", "a"}}})
	if first.ID == second.ID || s.Query(Query{}).Total != 2 {
		t.Fatalf("identical messages were not both recorded: %+v %+v", first, second)
	}
}

func TestEntriesAreTruncated(t *testing.T) {
	s := NewStore("")
	long := strings.Repeat("容", maxMessageBytes) // 3 bytes per rune
	e := s.Add(Entry{Message: long, Attrs: []Attr{{"error", long}}})
	if len(e.Message) > maxMessageBytes+len("…") || !utf8.ValidString(e.Message) || !strings.HasSuffix(e.Message, "…") {
		t.Fatalf("message not truncated safely: %d bytes", len(e.Message))
	}
	if len(e.Attrs[0].Value) > maxAttrValueBytes+len("…") || !utf8.ValidString(e.Attrs[0].Value) {
		t.Fatalf("attr not truncated safely: %d bytes", len(e.Attrs[0].Value))
	}
}

func TestEntriesOlderThanRetentionAreHidden(t *testing.T) {
	s := NewStore("")
	s.Add(Entry{Time: time.Now().Add(-RetentionAge - time.Hour), Message: "old"})
	s.Add(Entry{Message: "new"})
	if p := s.Query(Query{}); p.Total != 1 || p.Entries[0].Message != "new" {
		t.Fatalf("entries = %+v", p.Entries)
	}
}

func TestPersistenceContinuesIDs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	s := NewStore(dir)
	s.Add(Entry{Message: "one"})
	s.Add(Entry{Message: "two", Category: CategoryDocker})
	s.Close()

	s2 := NewStore(dir)
	defer s2.Close()
	got := s2.Query(Query{}).Entries
	if len(got) != 2 || got[0].Message != "two" || got[0].Category != CategoryDocker {
		t.Fatalf("restored: %+v", got)
	}
	if e := s2.Add(Entry{Message: "three"}); e.ID != 3 {
		t.Fatalf("next ID = %d, want 3", e.ID)
	}
	if segs := s2.segments(); len(segs) != 1 {
		t.Fatalf("restart on the same day should continue the segment, got %d segments", len(segs))
	}
}

func TestLongAndBrokenLines(t *testing.T) {
	dir := t.TempDir()
	ts := func(sec int) string {
		return time.Now().Add(time.Duration(sec) * time.Second).UTC().Format(time.RFC3339Nano)
	}
	huge := strings.Repeat("x", 2<<20)
	content := `{"id":1,"time":"` + ts(0) + `","level":"INFO","category":"app","msg":"first"}` + "\n" +
		`{"id":2,"time":"` + ts(1) + `","level":"INFO","category":"app","msg":"` + huge + `"}` + "\n" +
		"not json\n" +
		`{"id":3,"time":"` + ts(2) + `","level":"INFO","category":"app","msg":"third"}` + "\n" +
		`{"id":4,"time":"` + ts(3) + `","lev` // crash in the middle of a write
	if err := os.WriteFile(filepath.Join(dir, segmentName(1)), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(dir)
	got := s.Query(Query{}).Entries
	if len(got) != 3 || got[0].Message != "third" || got[2].Message != "first" {
		t.Fatalf("read %d entries", len(got))
	}
	if len(got[1].Message) > maxMessageBytes+len("…") {
		t.Fatalf("long message not truncated: %d bytes", len(got[1].Message))
	}
	if e := s.Add(Entry{Message: "after crash"}); e.ID != 4 {
		t.Fatalf("next ID = %d, want 4", e.ID)
	}
	s.Close()

	got = NewStore(dir).Query(Query{Limit: 1}).Entries
	if len(got) != 1 || got[0].Message != "after crash" {
		t.Fatalf("entry after partial line lost: %+v", got)
	}
}

func TestNewSegmentEachDay(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	defer s.Close()
	now := time.Now()
	s.Add(Entry{Time: now.Add(-24 * time.Hour), Message: "yesterday"})
	s.Add(Entry{Time: now, Message: "today"})
	if segs := s.segments(); len(segs) != 2 {
		t.Fatalf("got %d segments, want one per day", len(segs))
	}
	if p := s.Query(Query{}); p.Total != 2 {
		t.Fatalf("total = %d", p.Total)
	}
}

func TestSizeCapDropsOldestSegments(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	s.maxSegment = 1024
	s.maxTotal = 4096
	for i := 0; i < 200; i++ {
		s.Add(Entry{Message: fmt.Sprintf("entry %03d %s", i, strings.Repeat("x", 40))})
	}
	s.Close()

	var total int64
	for _, seg := range s.segments() {
		info, err := os.Stat(seg.path)
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	if total > s.maxTotal+s.maxSegment {
		t.Fatalf("segments use %d bytes, cap %d", total, s.maxTotal)
	}
	p := s.Query(Query{})
	if p.Entries[0].Message[:9] != "entry 199" || p.Total >= 200 {
		t.Fatalf("newest = %q, total = %d", p.Entries[0].Message, p.Total)
	}
	for i := 1; i < len(p.Entries); i++ {
		if p.Entries[i].ID >= p.Entries[i-1].ID {
			t.Fatalf("entries out of order: %d then %d", p.Entries[i-1].ID, p.Entries[i].ID)
		}
	}
}

func TestRetentionDeletesOldSegments(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	s.Add(Entry{Message: "old"})
	s.Close()
	old := s.segments()[0].path
	week := time.Now().Add(-RetentionAge - time.Hour)
	if err := os.Chtimes(old, week, week); err != nil {
		t.Fatal(err)
	}

	s2 := NewStore(dir)
	defer s2.Close()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("segment older than the retention period was kept: %v", err)
	}
	if e := s2.Add(Entry{Message: "new"}); e.ID != 2 {
		t.Fatalf("IDs must continue after pruning everything, got %d", e.ID)
	}
}

func TestLegacyFilesAreImported(t *testing.T) {
	base := t.TempDir()
	line := func(id int, msg string) string {
		return fmt.Sprintf(`{"id":%d,"time":"%s","level":"INFO","category":"app","msg":"%s"}`+"\n", id, time.Now().UTC().Format(time.RFC3339Nano), msg)
	}
	older := filepath.Join(base, "events.jsonl.1")
	current := filepath.Join(base, "events.jsonl")
	os.WriteFile(older, []byte(line(1, "a")+line(2, "b")), 0o644)
	os.WriteFile(current, []byte(line(3, "c")), 0o644)

	s := NewStore(filepath.Join(base, "logs"), older, current)
	defer s.Close()
	if p := s.Query(Query{}); p.Total != 3 || p.Entries[0].Message != "c" {
		t.Fatalf("imported entries: %+v", p.Entries)
	}
	for _, path := range []string{older, current} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s left behind: %v", path, err)
		}
	}
	if e := s.Add(Entry{Message: "d"}); e.ID != 4 {
		t.Fatalf("next ID = %d, want 4", e.ID)
	}
}

func TestHandlerRoutesCategoryAndAttrs(t *testing.T) {
	store := NewStore("")
	var out bytes.Buffer
	logger := slog.New(NewHandler(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}), store))

	logger.Debug("hidden")
	logger.Info("container up", CategoryKey, CategoryDocker, "container", "nginx")
	logger.With("component", "monitor").WithGroup("g").Warn("careful", "n", 3)

	got := store.Query(Query{}).Entries
	if len(got) != 2 {
		t.Fatalf("stored %d entries, want 2 (debug filtered)", len(got))
	}
	warn, info := got[0], got[1]
	if info.Category != CategoryDocker || len(info.Attrs) != 1 || info.Attrs[0] != (Attr{"container", "nginx"}) {
		t.Fatalf("info entry: %+v", info)
	}
	if warn.Category != CategoryApp || warn.Level != LevelWarn {
		t.Fatalf("warn entry: %+v", warn)
	}
	if len(warn.Attrs) != 2 || warn.Attrs[0].Key != "component" || warn.Attrs[1].Key != "g.n" {
		t.Fatalf("warn attrs: %+v", warn.Attrs)
	}
	if !strings.Contains(out.String(), "container up") {
		t.Fatalf("next handler did not receive record: %q", out.String())
	}
}

func TestHandlerPrefixesAttrsWithOpenGroups(t *testing.T) {
	store := NewStore("")
	logger := slog.New(NewHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), store))

	logger.With("a", 1).WithGroup("g").With("b", 2).WithGroup("h").Info("msg", "c", 3)

	got := store.Query(Query{}).Entries
	if len(got) != 1 {
		t.Fatalf("stored %d entries", len(got))
	}
	var keys []string
	for _, a := range got[0].Attrs {
		keys = append(keys, a.Key)
	}
	if strings.Join(keys, ",") != "a,g.b,g.h.c" {
		t.Fatalf("keys = %v, want [a g.b g.h.c]", keys)
	}
}

// BenchmarkQueryFullLog measures a page query over a full 4 MB log.
func BenchmarkQueryFullLog(b *testing.B) {
	s := NewStore(b.TempDir())
	defer s.Close()
	for i := 0; ; i++ {
		s.Add(Entry{Category: []string{CategoryApp, CategoryDocker, CategoryWeb}[i%3], Message: "容器已启动", Attrs: []Attr{
			{"event", "start"}, {"container", fmt.Sprintf("app-%d", i%40)}, {"id", "4516439112c1"}, {"image", "linuxserver/jackett:latest"},
		}})
		if i%1000 == 0 && s.activeSize > 0 && len(s.segments()) >= MaxTotalBytes/segmentMaxBytes {
			break
		}
	}
	b.Logf("entries on disk: %d", s.Query(Query{}).Total)
	for _, q := range []struct {
		name string
		q    Query
	}{
		{"newest", Query{Limit: 100}},
		{"category", Query{Category: CategoryDocker, Limit: 100}},
		{"search", Query{Search: "app-7", Limit: 100}},
		{"search-kv", Query{Search: "container=app-7", Limit: 100}},
	} {
		b.Run(q.name, func(b *testing.B) {
			for b.Loop() {
				s.Query(q.q)
			}
		})
	}
}
