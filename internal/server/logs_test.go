package server

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"watchcow/internal/eventlog"
)

func newLogTestServer(t *testing.T) (http.Handler, *eventlog.Store) {
	t.Helper()
	handler, _, _ := setupTestHandler(t)
	// Without WithEventLog the handler keeps its own in-memory run log.
	r := chi.NewRouter()
	handler.Mount(r)
	return r, handler.events
}

func doRequest(h http.Handler, method, target string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestLogsPageHasSidebarAndLoader(t *testing.T) {
	h, _ := newLogTestServer(t)
	w := doRequest(h, "GET", "/logs", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"WatchCow 运行日志",
		`is-active" href="logs"`,
		`href="./"`,
		`hx-get="logs/entries"`,
		`id="log-list"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("logs page missing %q", want)
		}
	}
}

func TestLogsPagePreselectsFilterFromQuery(t *testing.T) {
	h, _ := newLogTestServer(t)
	body := doRequest(h, "GET", "/logs?category=docker&level=warn&q=ng%22inx", nil).Body.String()
	if !strings.Contains(body, `<option value="docker" selected>`) {
		t.Error("category filter not preselected")
	}
	if !strings.Contains(body, `<option value="WARN" selected>`) {
		t.Error("level filter not preselected")
	}
	if strings.Contains(body, `value="ng"inx"`) {
		t.Error("search value must be HTML-escaped")
	}
}

func TestLogEntriesRendersAndFilters(t *testing.T) {
	h, store := newLogTestServer(t)
	store.Add(eventlog.Entry{Category: eventlog.CategoryDocker, Message: "容器已启动", Attrs: []eventlog.Attr{{Key: "container", Value: "nginx"}}})
	store.Add(eventlog.Entry{Category: eventlog.CategoryApp, Level: eventlog.LevelError, Message: "安装失败 <script>"})

	body := doRequest(h, "GET", "/logs/entries", nil).Body.String()
	if !strings.Contains(body, "容器已启动") || !strings.Contains(body, "安装失败") {
		t.Errorf("entries missing: %s", body)
	}
	if strings.Contains(body, "<script>") {
		t.Error("message must be HTML-escaped")
	}
	if !strings.Contains(body, "共 2 条记录") {
		t.Errorf("footer count missing: %s", body)
	}

	body = doRequest(h, "GET", "/logs/entries?category=docker", nil).Body.String()
	if !strings.Contains(body, "容器已启动") || strings.Contains(body, "安装失败") {
		t.Errorf("category filter failed: %s", body)
	}

	body = doRequest(h, "GET", "/logs/entries?level=error", nil).Body.String()
	if strings.Contains(body, "容器已启动") || !strings.Contains(body, "安装失败") {
		t.Errorf("level filter failed: %s", body)
	}

	body = doRequest(h, "GET", "/logs/entries?q=nothing-matches", nil).Body.String()
	if !strings.Contains(body, "没有匹配的日志") {
		t.Errorf("filtered empty state missing: %s", body)
	}
}

func TestDashboardOperationsAreLogged(t *testing.T) {
	h, store := newLogTestServer(t)

	doRequest(h, "GET", "/", nil)
	doRequest(h, "GET", "/logs", nil)
	// Background polling and HTMX partial loads must not flood the log.
	doRequest(h, "GET", "/containers", nil)
	doRequest(h, "GET", "/logs/entries", nil)
	doRequest(h, "GET", "/", map[string]string{"HX-Request": "true"})

	entries, _ := store.Query(eventlog.Query{Category: eventlog.CategoryWeb})
	if len(entries) != 2 {
		t.Fatalf("logged %d web entries, want 2: %+v", len(entries), entries)
	}
	if entries[1].Message != "打开配置面板" || entries[0].Message != "打开运行日志" {
		t.Errorf("unexpected messages: %q, %q", entries[1].Message, entries[0].Message)
	}
}

func TestSaveAndMissingContainerAreLogged(t *testing.T) {
	h, store := newLogTestServer(t)

	req := httptest.NewRequest("DELETE", "/containers/doesnotexist", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}

	entries, _ := store.Query(eventlog.Query{Category: eventlog.CategoryWeb})
	if len(entries) != 1 {
		t.Fatalf("entries = %+v", entries)
	}
	e := entries[0]
	if e.Message != "删除容器配置" || e.Level != eventlog.LevelWarn {
		t.Errorf("entry = %+v", e)
	}
	attrs := map[string]string{}
	for _, a := range e.Attrs {
		attrs[a.Key] = a.Value
	}
	if attrs["status"] != "404" || attrs["path"] != "/containers/doesnotexist" {
		t.Errorf("attrs = %v", attrs)
	}
}

func TestSaveRecordsContainerName(t *testing.T) {
	h, store := newLogTestServer(t)

	form := url.Values{"display_name": {"Nginx"}, "entry_port": {"8080"}}
	req := httptest.NewRequest("POST", "/containers/abc123", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}

	entries, _ := store.Query(eventlog.Query{Category: eventlog.CategoryWeb})
	if len(entries) != 1 || entries[0].Message != "保存容器配置" || entries[0].Level != eventlog.LevelInfo {
		t.Fatalf("entries = %+v", entries)
	}
	attrs := map[string]string{}
	for _, a := range entries[0].Attrs {
		attrs[a.Key] = a.Value
	}
	if attrs["container"] != "nginx" || attrs["status"] != "200" {
		t.Errorf("attrs = %v", attrs)
	}
}

func TestWithEventLogRecordsOperationsThroughLogger(t *testing.T) {
	handler, _, _ := setupTestHandler(t)
	store := eventlog.NewStore(100, "")
	var console strings.Builder
	logger := slog.New(eventlog.NewHandler(slog.NewTextHandler(&console, nil), store))
	WithEventLog(store, logger)(handler)
	r := chi.NewRouter()
	handler.Mount(r)

	doRequest(r, "GET", "/logs", nil)

	entries, _ := store.Query(eventlog.Query{Category: eventlog.CategoryWeb})
	if len(entries) != 1 || entries[0].Message != "打开运行日志" {
		t.Fatalf("entries = %+v", entries)
	}
	if !strings.Contains(console.String(), "打开运行日志") {
		t.Errorf("operation missing from console log: %q", console.String())
	}
}

func TestLogEntriesShowMoreAndRepeats(t *testing.T) {
	h, store := newLogTestServer(t)
	for i := 0; i < logPageLimit+5; i++ {
		store.Add(eventlog.Entry{Category: eventlog.CategoryDocker, Message: fmt.Sprintf("event %d", i)})
	}
	body := doRequest(h, "GET", "/logs/entries", nil).Body.String()
	// html/template pads numbers in JS attributes with spaces.
	if !strings.Contains(strings.ReplaceAll(body, " ", ""), fmt.Sprintf("watchcowLogs.more(%d)", 2*logPageLimit)) {
		t.Errorf("show more button missing: %s", body[len(body)-400:])
	}
	body = doRequest(h, "GET", fmt.Sprintf("/logs/entries?limit=%d", 2*logPageLimit), nil).Body.String()
	if strings.Contains(body, "watchcowLogs.more(") || !strings.Contains(body, "event 0") {
		t.Errorf("larger limit should show everything")
	}
	for _, raw := range []string{"abc", "-5", "999999"} {
		r := httptest.NewRequest("GET", "/logs/entries?limit="+raw, nil)
		if got := logLimitFromRequest(r); got < logPageLimit || got > eventlog.DefaultCapacity {
			t.Errorf("limit %q -> %d", raw, got)
		}
	}

	store.Add(eventlog.Entry{Message: "retrying"})
	store.Add(eventlog.Entry{Message: "retrying"})
	body = doRequest(h, "GET", "/logs/entries?category=app", nil).Body.String()
	if !strings.Contains(body, "重复 1 次") {
		t.Errorf("repeat badge missing: %s", body)
	}
}

func TestLogRowShowsDateForOlderEntries(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	today := newLogRow(eventlog.Entry{Time: now.Add(-time.Hour)}, now)
	if today.ShortDate != "" || today.Clock != "09:00:00" {
		t.Errorf("today row = %+v", today)
	}
	yesterday := newLogRow(eventlog.Entry{Time: now.Add(-24 * time.Hour)}, now)
	if yesterday.ShortDate != "12-07" {
		t.Errorf("yesterday ShortDate = %q", yesterday.ShortDate)
	}
	lastYear := newLogRow(eventlog.Entry{Time: now.AddDate(-1, 0, 0)}, now)
	if lastYear.ShortDate != "2025-12-08" {
		t.Errorf("last year ShortDate = %q", lastYear.ShortDate)
	}
}

func TestSearchIsCutOnCharacterBoundary(t *testing.T) {
	q := strings.Repeat("容", 100) // 300 bytes
	r := httptest.NewRequest("GET", "/logs/entries?q="+url.QueryEscape(q), nil)
	f := logFilterFromRequest(r)
	if len(f.Search) > maxLogSearchBytes || !utf8.ValidString(f.Search) {
		t.Fatalf("search cut badly: %d bytes, valid=%v", len(f.Search), utf8.ValidString(f.Search))
	}
}

func TestLogEntriesShowChineseAttrLabels(t *testing.T) {
	h, store := newLogTestServer(t)
	store.Add(eventlog.Entry{Category: eventlog.CategoryDocker, Message: "容器已启动", Attrs: []eventlog.Attr{
		{Key: "container", Value: "nginx"},
		{Key: "custom_key", Value: "v"},
	}})
	body := doRequest(h, "GET", "/logs/entries", nil).Body.String()
	if !strings.Contains(body, `title="container">容器</span>nginx`) {
		t.Errorf("known key should show a Chinese label: %s", body)
	}
	if !strings.Contains(body, `title="custom_key">custom_key</span>v`) {
		t.Errorf("unknown key should fall back to the key: %s", body)
	}
}
