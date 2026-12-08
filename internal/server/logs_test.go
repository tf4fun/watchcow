package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"watchcow/internal/eventlog"
)

func newLogTestServer(t *testing.T) (http.Handler, *eventlog.Store) {
	t.Helper()
	handler, _, _ := setupTestHandler(t)
	store := eventlog.NewStore(100, "")
	handler.SetEventLog(store)
	r := chi.NewRouter()
	handler.Mount(r)
	return r, store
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
