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

func TestStoreRingBufferKeepsNewest(t *testing.T) {
	s := NewStore(3, "")
	for i := 0; i < 5; i++ {
		s.Add(Entry{Message: string(rune('a' + i))})
	}
	got, total := s.Query(Query{})
	if total != 3 || len(got) != 3 {
		t.Fatalf("total=%d len=%d, want 3", total, len(got))
	}
	if got[0].Message != "e" || got[2].Message != "c" {
		t.Fatalf("unexpected order: %+v", got)
	}
	if got[0].ID != 5 || got[2].ID != 3 {
		t.Fatalf("IDs = %d..%d, want 5..3", got[0].ID, got[2].ID)
	}
}

func TestQueryFilters(t *testing.T) {
	s := NewStore(10, "")
	s.Add(Entry{Category: CategoryDocker, Level: LevelInfo, Message: "容器已启动", Attrs: []Attr{{"container", "nginx"}}})
	s.Add(Entry{Category: CategoryWeb, Level: LevelWarn, Message: "bad request"})
	s.Add(Entry{Category: CategoryApp, Level: LevelError, Message: "boom"})

	if got, _ := s.Query(Query{Category: CategoryDocker}); len(got) != 1 {
		t.Fatalf("category filter: %d", len(got))
	}
	if got, _ := s.Query(Query{MinLevel: LevelWarn}); len(got) != 2 {
		t.Fatalf("level filter: %d", len(got))
	}
	if got, _ := s.Query(Query{Search: "NGINX"}); len(got) != 1 {
		t.Fatalf("search filter: %d", len(got))
	}
	got, total := s.Query(Query{Limit: 1})
	if len(got) != 1 || total != 3 || got[0].Message != "boom" {
		t.Fatalf("limit: len=%d total=%d %+v", len(got), total, got)
	}
}

func TestRepeatedAppMessagesAreFolded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	s := NewStore(10, path)
	defer s.Close()
	start := time.Now()

	first := s.Add(Entry{Time: start, Level: LevelInfo, Message: "waiting", Attrs: []Attr{{"app", "a"}}})
	s.Add(Entry{Time: start.Add(time.Second), Level: LevelInfo, Message: "other"})
	for i := 1; i <= 3; i++ {
		e := s.Add(Entry{Time: start.Add(time.Duration(i) * 15 * time.Second), Level: LevelInfo, Message: "waiting", Attrs: []Attr{{"app", "a"}}})
		if e.ID != first.ID || e.Repeat != i {
			t.Fatalf("repeat %d: got ID %d repeat %d", i, e.ID, e.Repeat)
		}
	}
	// Different attributes, a different category or level are not repeats.
	s.Add(Entry{Time: start.Add(time.Minute), Level: LevelInfo, Message: "waiting", Attrs: []Attr{{"app", "b"}}})
	s.Add(Entry{Time: start.Add(time.Minute), Level: LevelWarn, Message: "waiting", Attrs: []Attr{{"app", "a"}}})
	s.Add(Entry{Time: start.Add(time.Minute), Category: CategoryDocker, Message: "容器已启动"})
	s.Add(Entry{Time: start.Add(time.Minute), Category: CategoryDocker, Message: "容器已启动"})

	got, total := s.Query(Query{})
	if total != 6 {
		t.Fatalf("total = %d, want 6: %+v", total, got)
	}
	folded := got[len(got)-1]
	if folded.Repeat != 3 || !folded.LastTime.Equal(start.Add(45*time.Second)) {
		t.Fatalf("folded entry: %+v", folded)
	}

	// Repeats are not written to disk.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), `"msg":"waiting"`); n != 3 {
		t.Fatalf("persisted %d waiting lines, want 3", n)
	}

	// After the window the message is recorded again.
	e := s.Add(Entry{Time: start.Add(RepeatWindow), Level: LevelInfo, Message: "waiting", Attrs: []Attr{{"app", "a"}}})
	if e.ID == first.ID || e.Repeat != 0 {
		t.Fatalf("after window: %+v", e)
	}
}

func TestRepeatOfEvictedEntryIsRecordedAgain(t *testing.T) {
	s := NewStore(2, "")
	first := s.Add(Entry{Message: "x"})
	s.Add(Entry{Message: "y"})
	s.Add(Entry{Message: "z"}) // evicts x
	if e := s.Add(Entry{Message: "x"}); e.ID == first.ID {
		t.Fatalf("evicted entry was reused: %+v", e)
	}
}

func TestEntriesAreTruncated(t *testing.T) {
	s := NewStore(10, "")
	long := strings.Repeat("容", maxMessageBytes) // 3 bytes per rune
	e := s.Add(Entry{Message: long, Attrs: []Attr{{"error", long}}})
	if len(e.Message) > maxMessageBytes+len("…") || !utf8.ValidString(e.Message) || !strings.HasSuffix(e.Message, "…") {
		t.Fatalf("message not truncated safely: %d bytes", len(e.Message))
	}
	if len(e.Attrs[0].Value) > maxAttrValueBytes+len("…") || !utf8.ValidString(e.Attrs[0].Value) {
		t.Fatalf("attr not truncated safely: %d bytes", len(e.Attrs[0].Value))
	}
}

func TestPersistenceRestoresAndContinuesIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "events.jsonl")
	s := NewStore(10, path)
	s.Add(Entry{Message: "one"})
	s.Add(Entry{Message: "two", Category: CategoryDocker})
	s.Close()

	s2 := NewStore(10, path)
	defer s2.Close()
	got, _ := s2.Query(Query{})
	if len(got) != 2 || got[0].Message != "two" || got[0].Category != CategoryDocker {
		t.Fatalf("restored: %+v", got)
	}
	if e := s2.Add(Entry{Message: "three"}); e.ID != 3 {
		t.Fatalf("next ID = %d, want 3", e.ID)
	}
}

func TestRestoreSurvivesLongAndBrokenLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	huge := strings.Repeat("x", 2<<20) // longer than any scanner buffer
	content := `{"id":1,"time":"2026-01-01T00:00:00Z","level":"INFO","category":"app","msg":"first"}` + "\n" +
		`{"id":2,"time":"2026-01-01T00:00:01Z","level":"INFO","category":"app","msg":"` + huge + `"}` + "\n" +
		"not json\n" +
		`{"id":3,"time":"2026-01-01T00:00:02Z","level":"INFO","category":"app","msg":"third"}` + "\n" +
		`{"id":4,"time":"2026-01-01T00:00:03Z","lev` // crash in the middle of a write
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewStore(10, path)
	got, _ := s.Query(Query{})
	if len(got) != 3 || got[0].Message != "third" || got[2].Message != "first" {
		t.Fatalf("restored: %d entries %+v", len(got), got[0])
	}
	if len(got[1].Message) > maxMessageBytes+len("…") {
		t.Fatalf("restored long message not truncated: %d bytes", len(got[1].Message))
	}
	s.Add(Entry{Message: "after crash"})
	s.Close()

	// The entry written after the broken line must survive another restart.
	s2 := NewStore(10, path)
	defer s2.Close()
	got, _ = s2.Query(Query{Limit: 1})
	if len(got) != 1 || got[0].Message != "after crash" || got[0].ID != 4 {
		t.Fatalf("entry after partial line lost: %+v", got)
	}
}

func TestRotationKeepsPreviousFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	s := NewStore(100, path)
	s.maxBytes = 512
	for i := 0; i < 20; i++ {
		s.Add(Entry{Message: fmt.Sprintf("entry %02d", i)})
	}
	s.Close()
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}

	s2 := NewStore(100, path)
	defer s2.Close()
	got, _ := s2.Query(Query{})
	if len(got) == 0 || got[0].Message != "entry 19" {
		t.Fatalf("restored newest: %+v", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i].ID >= got[i-1].ID {
			t.Fatalf("restored entries out of order: %d then %d", got[i-1].ID, got[i].ID)
		}
	}
}

func TestHandlerRoutesCategoryAndAttrs(t *testing.T) {
	store := NewStore(10, "")
	var out bytes.Buffer
	logger := slog.New(NewHandler(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelInfo}), store))

	logger.Debug("hidden")
	logger.Info("container up", CategoryKey, CategoryDocker, "container", "nginx")
	logger.With("component", "monitor").WithGroup("g").Warn("careful", "n", 3)

	got, _ := store.Query(Query{})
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
	store := NewStore(10, "")
	logger := slog.New(NewHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), store))

	logger.With("a", 1).WithGroup("g").With("b", 2).WithGroup("h").Info("msg", "c", 3)

	got, _ := store.Query(Query{})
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
