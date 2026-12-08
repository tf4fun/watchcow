package eventlog

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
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
	if s.LastID() != 5 {
		t.Fatalf("LastID = %d, want 5", s.LastID())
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
	if got, _ := s.Query(Query{AfterID: 2}); len(got) != 1 || got[0].Message != "boom" {
		t.Fatalf("after filter: %+v", got)
	}
	got, total := s.Query(Query{Limit: 1})
	if len(got) != 1 || total != 3 {
		t.Fatalf("limit: len=%d total=%d", len(got), total)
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

func TestRotationKeepsPreviousFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	s := NewStore(10, path)
	defer s.Close()
	big := strings.Repeat("x", 1<<20)
	s.Add(Entry{Message: big})
	s.Add(Entry{Message: big}) // crosses the 2 MiB threshold
	s.Add(Entry{Message: "after"})

	s2 := NewStore(10, path)
	defer s2.Close()
	got, _ := s2.Query(Query{Limit: 1})
	if len(got) != 1 || got[0].Message != "after" {
		t.Fatalf("restored newest: %+v", got)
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
