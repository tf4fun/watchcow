package server

import (
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"watchcow/internal/eventlog"
	"watchcow/web"
)

const (
	logPageLimit    = 200
	logRefreshEvery = "3s"
)

// --- request logging --------------------------------------------------------

type requestNoteKey struct{}

// requestNote lets handlers attach details to the request's log entry.
type requestNote struct {
	mu    sync.Mutex
	attrs []eventlog.Attr
}

// noteRequest adds a detail (e.g. the container name) to the current
// request's log entry. It is a no-op when request logging is disabled.
func noteRequest(r *http.Request, key, value string) {
	note, _ := r.Context().Value(requestNoteKey{}).(*requestNote)
	if note == nil || value == "" {
		return
	}
	note.mu.Lock()
	note.attrs = append(note.attrs, eventlog.Attr{Key: key, Value: value})
	note.mu.Unlock()
}

// describeRequest returns a readable description of a dashboard request, or
// ok=false for background polling that should not be logged.
func describeRequest(r *http.Request) (string, bool) {
	path := strings.TrimSuffix(r.URL.Path, "/")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		switch {
		case path == "":
			if r.Header.Get("HX-Request") != "" {
				return "", false
			}
			return "打开配置面板", true
		case path == "/logs":
			if r.Header.Get("HX-Request") != "" {
				return "", false
			}
			return "打开运行日志", true
		case path == "/containers", path == "/logs/entries":
			return "", false // periodic refresh
		case strings.HasPrefix(path, "/containers/"):
			return "打开容器配置", true
		}
	case http.MethodPost:
		if strings.HasPrefix(path, "/containers/") {
			return "保存容器配置", true
		}
	case http.MethodDelete:
		if strings.HasPrefix(path, "/containers/") {
			return "删除容器配置", true
		}
	}
	return r.Method + " " + r.URL.Path, true
}

// logRequests records dashboard operations in the event log.
func (h *DashboardHandler) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		message, ok := describeRequest(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}

		note := &requestNote{}
		r = r.WithContext(context.WithValue(r.Context(), requestNoteKey{}, note))
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		start := time.Now()
		next.ServeHTTP(ww, r)

		status := ww.Status()
		if status == 0 {
			status = http.StatusOK
		}
		level := eventlog.LevelInfo
		switch {
		case status >= 500:
			level = eventlog.LevelError
		case status >= 400:
			level = eventlog.LevelWarn
		}

		attrs := []eventlog.Attr{{Key: "path", Value: r.URL.Path}}
		note.mu.Lock()
		attrs = append(attrs, note.attrs...)
		note.mu.Unlock()
		attrs = append(attrs,
			eventlog.Attr{Key: "status", Value: fmt.Sprint(status)},
			eventlog.Attr{Key: "duration", Value: time.Since(start).Round(time.Millisecond).String()},
		)
		if client := clientAddress(r); client != "" {
			attrs = append(attrs, eventlog.Attr{Key: "client", Value: client})
		}

		h.events.Add(eventlog.Entry{
			Level:    level,
			Category: eventlog.CategoryWeb,
			Message:  message,
			Attrs:    attrs,
		})
	})
}

// clientAddress returns the browser's address when the CGI proxy forwarded it.
func clientAddress(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	return ""
}

// pageData holds what every full page needs: embedded assets and the active
// sidebar entry.
type pageData struct {
	BulmaCSS template.CSS
	ThemeCSS template.CSS
	HtmxJS   template.JS
	Active   string // "dashboard" or "logs"
}

// --- log page ---------------------------------------------------------------

type logFilter struct {
	Category string
	Level    string
	Search   string
}

func logFilterFromRequest(r *http.Request) logFilter {
	f := logFilter{
		Category: r.URL.Query().Get("category"),
		Level:    strings.ToUpper(r.URL.Query().Get("level")),
		Search:   strings.TrimSpace(r.URL.Query().Get("q")),
	}
	switch f.Category {
	case eventlog.CategoryApp, eventlog.CategoryDocker, eventlog.CategoryWeb:
	default:
		f.Category = ""
	}
	switch f.Level {
	case eventlog.LevelInfo, eventlog.LevelWarn, eventlog.LevelError, eventlog.LevelDebug:
	default:
		f.Level = ""
	}
	if len(f.Search) > 200 {
		f.Search = f.Search[:200]
	}
	return f
}

type logsPageData struct {
	pageData
	Filter  logFilter
	Refresh string
}

type logRow struct {
	eventlog.Entry
	Clock string
	Date  string
	Label string // human readable category
}

type logListData struct {
	Rows     []logRow
	Total    int
	Shown    int
	Limit    int
	Filtered bool
}

func categoryLabel(category string) string {
	switch category {
	case eventlog.CategoryDocker:
		return "Docker"
	case eventlog.CategoryWeb:
		return "页面操作"
	default:
		return "软件"
	}
}

// handleLogs renders the run log page.
func (h *DashboardHandler) handleLogs(w http.ResponseWriter, r *http.Request) {
	base, err := h.pageData("logs")
	if err != nil {
		h.renderError(w, http.StatusInternalServerError, err.Error())
		return
	}
	data := logsPageData{pageData: base, Filter: logFilterFromRequest(r), Refresh: logRefreshEvery}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, "logs", data); err != nil {
		slog.Error("Failed to render logs page", "error", err)
	}
}

// handleLogEntries renders the log table partial (HTMX).
func (h *DashboardHandler) handleLogEntries(w http.ResponseWriter, r *http.Request) {
	filter := logFilterFromRequest(r)
	entries, total := h.events.Query(eventlog.Query{
		Category: filter.Category,
		MinLevel: filter.Level,
		Search:   filter.Search,
		Limit:    logPageLimit,
	})

	rows := make([]logRow, len(entries))
	for i, e := range entries {
		rows[i] = logRow{
			Entry: e,
			Clock: e.Time.Format("15:04:05"),
			Date:  e.Time.Format("2006-01-02"),
			Label: categoryLabel(e.Category),
		}
	}

	data := logListData{
		Rows:     rows,
		Total:    total,
		Shown:    len(rows),
		Limit:    logPageLimit,
		Filtered: filter != logFilter{},
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.tmpl.ExecuteTemplate(w, "logs_list", data); err != nil {
		slog.Error("Failed to render log list", "error", err)
	}
}

// pageData loads the shared assets for a full page.
func (h *DashboardHandler) pageData(active string) (pageData, error) {
	css, err := web.Assets.ReadFile("css/bulma.min.css")
	if err != nil {
		return pageData{}, fmt.Errorf("加载 CSS 失败")
	}
	theme, err := web.Assets.ReadFile("css/dashboard.css")
	if err != nil {
		return pageData{}, fmt.Errorf("加载主题样式失败")
	}
	js, err := web.Assets.ReadFile("js/htmx.min.js")
	if err != nil {
		return pageData{}, fmt.Errorf("加载 HTMX 失败")
	}
	return pageData{
		BulmaCSS: template.CSS(css),
		ThemeCSS: template.CSS(theme),
		HtmxJS:   template.JS(js),
		Active:   active,
	}, nil
}
