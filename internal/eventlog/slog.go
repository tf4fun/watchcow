package eventlog

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// CategoryKey is the slog attribute that routes a record to a category,
// e.g. slog.Info("...", eventlog.CategoryKey, eventlog.CategoryDocker).
const CategoryKey = "category"

// Handler is a slog.Handler that forwards records to next and also stores
// them. Records without a category attribute are filed as CategoryApp.
type Handler struct {
	next   slog.Handler
	store  *Store
	attrs  []groupedAttr // from WithAttrs, with the groups open at that time
	groups []string      // groups opened by WithGroup
}

type groupedAttr struct {
	attr   slog.Attr
	groups []string
}

// NewHandler wraps next so that every record it accepts is also stored.
func NewHandler(next slog.Handler, store *Store) *Handler {
	return &Handler{next: next, store: store}
}

// Enabled implements slog.Handler.
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

// Handle implements slog.Handler.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	entry := Entry{
		Time:     r.Time,
		Level:    levelName(r.Level),
		Category: CategoryApp,
		Message:  r.Message,
	}
	for _, ga := range h.attrs {
		collect(&entry, ga.attr, ga.groups)
	}
	r.Attrs(func(a slog.Attr) bool {
		collect(&entry, a, h.groups)
		return true
	})
	// Blank spacer lines are useful on the console but meaningless in the log.
	if strings.TrimSpace(r.Message) != "" {
		h.store.Add(entry)
	}
	return h.next.Handle(ctx, r)
}

// WithAttrs implements slog.Handler.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.next = h.next.WithAttrs(attrs)
	clone.attrs = append([]groupedAttr(nil), h.attrs...)
	for _, a := range attrs {
		clone.attrs = append(clone.attrs, groupedAttr{attr: a, groups: h.groups})
	}
	return &clone
}

// WithGroup implements slog.Handler.
func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.next = h.next.WithGroup(name)
	clone.groups = append(append([]string(nil), h.groups...), name)
	return &clone
}

func collect(e *Entry, a slog.Attr, groups []string) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		sub := append(append([]string(nil), groups...), a.Key)
		for _, ga := range a.Value.Group() {
			collect(e, ga, sub)
		}
		return
	}
	if a.Key == CategoryKey && len(groups) == 0 {
		e.Category = a.Value.String()
		return
	}
	key := a.Key
	for i := len(groups) - 1; i >= 0; i-- {
		key = groups[i] + "." + key
	}
	e.Attrs = append(e.Attrs, Attr{Key: key, Value: fmt.Sprint(a.Value.Any())})
}

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return LevelError
	case l >= slog.LevelWarn:
		return LevelWarn
	case l >= slog.LevelInfo:
		return LevelInfo
	default:
		return LevelDebug
	}
}
