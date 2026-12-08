package server

import (
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5/middleware"

	"watchcow/internal/eventlog"
	"watchcow/web"
)

const (
	logPageLimit      = 200
	logRefreshEvery   = "3s"
	maxLogSearchBytes = 200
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
		level := slog.LevelInfo
		switch {
		case status >= 500:
			level = slog.LevelError
		case status >= 400:
			level = slog.LevelWarn
		}

		attrs := []slog.Attr{
			slog.String(eventlog.CategoryKey, eventlog.CategoryWeb),
			slog.String("path", r.URL.Path),
		}
		note.mu.Lock()
		for _, a := range note.attrs {
			attrs = append(attrs, slog.String(a.Key, a.Value))
		}
		note.mu.Unlock()
		attrs = append(attrs,
			slog.Int("status", status),
			slog.String("duration", time.Since(start).Round(time.Millisecond).String()),
		)
		if client := clientAddress(r); client != "" {
			attrs = append(attrs, slog.String("client", client))
		}

		// Logged through slog so the operation also reaches the console.
		h.logger.LogAttrs(r.Context(), level, message, attrs...)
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
	// Cut on a character boundary so Chinese search terms stay valid UTF-8.
	f.Search = cutUTF8(f.Search, maxLogSearchBytes)
	return f
}

// cutUTF8 shortens s to at most max bytes without splitting a character.
func cutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

// logLimitFromRequest returns how many entries to show: logPageLimit by
// default, raised in logPageLimit steps by "show more", capped at what the
// store keeps.
func logLimitFromRequest(r *http.Request) int {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < logPageLimit {
		return logPageLimit
	}
	return min(limit, eventlog.DefaultCapacity)
}

type logsPageData struct {
	pageData
	Filter  logFilter
	Limit   int
	Refresh string
}

type logRow struct {
	eventlog.Entry
	Attrs     []logAttr // shadows Entry.Attrs with display labels
	Clock     string    // time of day
	ShortDate string    // month-day, set only for entries not from today
	Title     string    // full timestamp for the tooltip
	LastClock string    // time of the newest folded repeat
	Label     string    // human readable category
}

type logListData struct {
	Rows      []logRow
	Total     int
	Shown     int
	NextLimit int // limit for "show more"; 0 when everything is shown
	Filtered  bool
}

// logAttr is an entry attribute with a Chinese label for display. Keys stay
// English in code and in events.jsonl so they remain stable and greppable.
type logAttr struct {
	Key   string
	Label string
	Value string
}

var attrLabels = map[string]string{
	"app":             "应用",
	"appName":         "应用",
	"appname":         "应用",
	"container":       "容器",
	"id":              "ID",
	"image":           "镜像",
	"error":           "错误",
	"event":           "事件",
	"exit_code":       "退出码",
	"signal":          "信号",
	"old_name":        "原名称",
	"status":          "状态",
	"state":           "状态",
	"path":            "路径",
	"duration":        "耗时",
	"client":          "客户端",
	"key":             "配置标识",
	"old_key":         "原配置标识",
	"new_key":         "新配置标识",
	"revision":        "版本",
	"volume":          "存储卷",
	"label":           "标签",
	"labels":          "标签",
	"appDir":          "目录",
	"output":          "输出",
	"configs":         "配置数",
	"count":           "数量",
	"entries":         "入口数",
	"type":            "类型",
	"size":            "大小",
	"filename":        "文件名",
	"retry":           "重试",
	"has_icon":        "含图标",
	"content_changed": "内容已变更",
}

func attrLabel(key string) string {
	if label, ok := attrLabels[key]; ok {
		return label
	}
	return key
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

func newLogRow(e eventlog.Entry, now time.Time) logRow {
	t := e.Time.In(now.Location())
	row := logRow{
		Entry: e,
		Clock: t.Format("15:04:05"),
		Title: t.Format("2006-01-02 15:04:05"),
		Label: categoryLabel(e.Category),
	}
	for _, a := range e.Attrs {
		row.Attrs = append(row.Attrs, logAttr{Key: a.Key, Label: attrLabel(a.Key), Value: a.Value})
	}
	if y, m, d := t.Date(); y != now.Year() || m != now.Month() || d != now.Day() {
		row.ShortDate = t.Format("01-02")
		if y != now.Year() {
			row.ShortDate = t.Format("2006-01-02")
		}
	}
	if e.Repeat > 0 {
		last := e.LastTime.In(now.Location())
		row.LastClock = last.Format("15:04:05")
		if last.YearDay() != t.YearDay() || last.Year() != t.Year() {
			row.LastClock = last.Format("01-02 15:04:05")
		}
	}
	return row
}

// handleLogs renders the run log page.
func (h *DashboardHandler) handleLogs(w http.ResponseWriter, r *http.Request) {
	base, err := h.pageData("logs")
	if err != nil {
		h.renderError(w, http.StatusInternalServerError, err.Error())
		return
	}
	data := logsPageData{
		pageData: base,
		Filter:   logFilterFromRequest(r),
		Limit:    logLimitFromRequest(r),
		Refresh:  logRefreshEvery,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, "logs", data); err != nil {
		slog.Error("渲染运行日志页面失败", "error", err)
	}
}

// handleLogEntries renders the log list partial (HTMX).
func (h *DashboardHandler) handleLogEntries(w http.ResponseWriter, r *http.Request) {
	filter := logFilterFromRequest(r)
	limit := logLimitFromRequest(r)
	entries, total := h.events.Query(eventlog.Query{
		Category: filter.Category,
		MinLevel: filter.Level,
		Search:   filter.Search,
		Limit:    limit,
	})

	now := time.Now()
	rows := make([]logRow, len(entries))
	for i, e := range entries {
		rows[i] = newLogRow(e, now)
	}

	data := logListData{
		Rows:     rows,
		Total:    total,
		Shown:    len(rows),
		Filtered: filter != logFilter{},
	}
	if total > len(rows) {
		data.NextLimit = min(limit+logPageLimit, eventlog.DefaultCapacity)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.tmpl.ExecuteTemplate(w, "logs_list", data); err != nil {
		slog.Error("渲染日志列表失败", "error", err)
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
