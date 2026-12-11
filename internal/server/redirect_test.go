package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"watchcow/internal/app"
	"watchcow/internal/docker"
)

// createTestLookup supplies the apps used in HTTP rendering tests.
func createTestLookup() func(context.Context, string) (*app.App, error) {
	registry := app.NewRegistry()

	// Add test app: watchcow.nginx with redirect
	registry.Register(&app.App{
		AppName:     "watchcow.nginx",
		DisplayName: "Nginx",
		ContainerID: "abc123",
		Entries: []app.Entry{
			{
				Name:     "",
				Title:    "Nginx",
				Protocol: "http",
				Port:     "27890",
				Redirect: "https://www.bilibili.com",
			},
		},
	})

	// Add test app: watchcow.testapp with multiple entries
	registry.Register(&app.App{
		AppName:     "watchcow.testapp",
		DisplayName: "Test App",
		ContainerID: "def456",
		Entries: []app.Entry{
			{
				Name:     "",
				Title:    "Default",
				Port:     "8080",
				Redirect: "https://example.com",
			},
			{
				Name:     "admin",
				Title:    "Admin Panel",
				Port:     "8081",
				Redirect: "https://admin.example.com",
			},
		},
	})

	// Add test app without redirect
	registry.Register(&app.App{
		AppName:     "watchcow.noredirect",
		DisplayName: "No Redirect",
		ContainerID: "ghi789",
		Entries: []app.Entry{
			{
				Name:  "",
				Title: "Default",
				Port:  "9000",
				// No redirect configured
			},
		},
	})

	return func(_ context.Context, name string) (*app.App, error) { return registry.Get(name), nil }
}

// TestRedirectHandler_AppLookup tests redirect via app registry lookup
func TestRedirectHandler_AppLookup(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	// Test: /redirect/watchcow.nginx/_/index.html (default entry)
	req := httptest.NewRequest("GET", "/redirect/watchcow.nginx/_/index.html", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
		t.Errorf("response body: %s", w.Body.String())
	}

	body := w.Body.String()
	if !strings.Contains(body, "bilibili.com") {
		t.Errorf("response should contain redirect host 'bilibili.com'")
	}
	if !strings.Contains(body, "27890") {
		t.Errorf("response should contain container port '27890'")
	}
	if !strings.Contains(body, "/index.html") {
		t.Errorf("response should contain path '/index.html'")
	}
	if !strings.Contains(body, `const CONTAINER_PROTOCOL = 'http'`) {
		t.Error("response should use the entry protocol for local redirects")
	}
	if strings.Contains(body, "localAccessible || isLocalHostname()") {
		t.Error("failed local probes must fall back to the external redirect")
	}
	if !strings.Contains(body, "Boolean(CONTAINER_PORT) && window.location.protocol === 'https:' && CONTAINER_PROTOCOL !== 'https'") {
		t.Error("HTTPS pages must bypass the browser-blocked probe for local HTTP services")
	}
	mixedContentCheck := strings.Index(body, "if (isMixedContentProbeBlocked())")
	localProbe := strings.Index(body, "const localAccessible = await checkLocalAccess()")
	if mixedContentCheck == -1 || localProbe == -1 || mixedContentCheck > localProbe {
		t.Error("mixed-content fallback must run before the local fetch probe")
	}
}

// TestRedirectHandler_NamedEntry tests redirect with named entry
func TestRedirectHandler_NamedEntry(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	// Test: /redirect/watchcow.testapp/admin/dashboard
	req := httptest.NewRequest("GET", "/redirect/watchcow.testapp/admin/dashboard", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "admin.example.com") {
		t.Errorf("response should contain redirect host 'admin.example.com'")
	}
	if !strings.Contains(body, "8081") {
		t.Errorf("response should contain container port '8081'")
	}
}

// TestRedirectHandler_RootPath tests redirect with root path
func TestRedirectHandler_RootPath(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	// Test: /redirect/watchcow.testapp/_ (default entry, root path)
	req := httptest.NewRequest("GET", "/redirect/watchcow.testapp/_", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "example.com") {
		t.Errorf("response should contain redirect host 'example.com'")
	}
}

// TestRedirectHandler_WithQueryString tests redirect with query string
func TestRedirectHandler_WithQueryString(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	req := httptest.NewRequest("GET", "/redirect/watchcow.testapp/_/api/data?foo=bar&baz=123", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	for _, part := range []string{"foo", "bar", "baz", "123"} {
		if !strings.Contains(body, part) {
			t.Errorf("response should preserve query component %q", part)
		}
	}
}

// TestRedirectHandler_AppNotFound tests error when app not found
func TestRedirectHandler_AppNotFound(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	req := httptest.NewRequest("GET", "/redirect/nonexistent.app/_/path", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "App not found") {
		t.Errorf("response should contain 'App not found' error message")
	}
}

func TestRedirectHandler_ErrorEscapesHTML(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	req := httptest.NewRequest("GET", "/redirect/%3Cimg%20src=x%20onerror=alert(1)%3E/_/path", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if strings.Contains(body, `<img src=x onerror=alert(1)>`) {
		t.Fatalf("response contains unescaped img tag: %s", body)
	}
	if !strings.Contains(body, "&lt;img src=x onerror=alert(1)&gt;") {
		t.Errorf("response should contain escaped img tag, got: %s", body)
	}
}

// TestRedirectHandler_EntryNotFound tests error when entry not found
func TestRedirectHandler_EntryNotFound(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	req := httptest.NewRequest("GET", "/redirect/watchcow.testapp/nonexistent/path", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected status 404, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "Entry not found") {
		t.Errorf("response should contain 'Entry not found' error message")
	}
}

// TestRedirectHandler_NoRedirectConfigured tests error when entry has no redirect
func TestRedirectHandler_NoRedirectConfigured(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	req := httptest.NewRequest("GET", "/redirect/watchcow.noredirect/_/path", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "does not have redirect configured") {
		t.Errorf("response should contain 'does not have redirect configured' error message")
	}
}

// TestRedirectHandler_InvalidPath tests error for invalid path format
func TestRedirectHandler_InvalidPath(t *testing.T) {
	handler := NewRedirectHandler(createTestLookup())

	// Only appname, no entry
	req := httptest.NewRequest("GET", "/redirect/watchcow.testapp", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", resp.StatusCode)
	}

	body := w.Body.String()
	if !strings.Contains(body, "Invalid path format") {
		t.Errorf("response should contain 'Invalid path format' error message")
	}
}

// TestParseRedirectHost tests the parseRedirectHost function
func TestParseRedirectHost(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		expectedBase  string
		expectedPath  string
		expectedQuery string
	}{
		{
			name:          "simple hostname",
			input:         "example.com",
			expectedBase:  "example.com",
			expectedPath:  "",
			expectedQuery: "",
		},
		{
			name:          "hostname with port",
			input:         "example.com:8080",
			expectedBase:  "example.com:8080",
			expectedPath:  "",
			expectedQuery: "",
		},
		{
			name:          "full URL with https",
			input:         "https://example.com",
			expectedBase:  "https://example.com",
			expectedPath:  "",
			expectedQuery: "",
		},
		{
			name:          "URL with path",
			input:         "https://example.com/api/v1",
			expectedBase:  "https://example.com",
			expectedPath:  "/api/v1",
			expectedQuery: "",
		},
		{
			name:          "URL with query",
			input:         "https://example.com/api?key=value",
			expectedBase:  "https://example.com",
			expectedPath:  "/api",
			expectedQuery: "key=value",
		},
		{
			name:          "hostname with path (no scheme)",
			input:         "example.com/path/to/resource",
			expectedBase:  "example.com",
			expectedPath:  "/path/to/resource",
			expectedQuery: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseRedirectHost(tt.input)
			if result.Base != tt.expectedBase {
				t.Errorf("Base: expected %q, got %q", tt.expectedBase, result.Base)
			}
			if result.Path != tt.expectedPath {
				t.Errorf("Path: expected %q, got %q", tt.expectedPath, result.Path)
			}
			if result.Query != tt.expectedQuery {
				t.Errorf("Query: expected %q, got %q", tt.expectedQuery, result.Query)
			}
		})
	}
}

// TestSanitizeQueryString tests the sanitizeQueryString function
func TestSanitizeQueryString(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "valid simple query",
			input:    "foo=bar",
			expected: "foo=bar",
		},
		{
			name:     "valid multiple params",
			input:    "foo=bar&baz=123",
			expected: "foo=bar&baz=123",
		},
		{
			name:     "valid with encoded chars",
			input:    "name=hello%20world",
			expected: "name=hello%20world",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "invalid with script",
			input:    "foo=<script>alert(1)</script>",
			expected: "",
		},
		{
			name:     "invalid with quotes",
			input:    "foo=\"bar\"",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := sanitizeQueryString(tt.input)
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestLiveRedirectsBeforeFirstScan(t *testing.T) {
	h, storage, _ := setupTestHandler(t)
	lister := h.lister.(*mockContainerLister)
	router := NewRouter(NewRedirectHandler(h.ResolveRedirectApp), h)
	request := func(path string, status int, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s: status %d, want %d with %q", path, w.Code, status, want)
		}
	}

	labels := lister.containers[1].Labels
	labels["watchcow.appname"] = "custom.redis"
	labels["watchcow.admin.redirect"] = "https://first.example"
	request("/redirect/custom.redis/admin", 200, "first.example")
	labels["watchcow.admin.redirect"] = "https://second.example"
	request("/redirect/custom.redis/admin", 200, "second.example")
	request("/redirect/watchcow.redis/admin", 404, "App not found")

	cfg := &StoredConfig{Key: "nginx:alpine|80:8080", AppName: "watchcow.nginx", Entries: []StoredEntry{{Redirect: "https://applied.example"}}}
	if err := storage.Set(cfg); err != nil {
		t.Fatal(err)
	}
	// Reopen the store to simulate a cold process loading persisted routes
	// without any background monitor scan, then mutate through the live store.
	cold, err := NewDashboardStorage()
	if err != nil {
		t.Fatal(err)
	}
	h.storage = cold
	request("/redirect/watchcow.nginx/_", 200, "applied.example")
	cfg.Pending, cfg.Revision = true, "new"
	cfg.Entries[0].Redirect = "https://updated.example"
	if err := cold.Set(cfg); err != nil {
		t.Fatal(err)
	}
	if err := cold.MarkFailed(string(cfg.Key), "new", "install failed"); err != nil {
		t.Fatal(err)
	}
	request("/containers", 200, "install failed")
	request("/redirect/watchcow.nginx/_", 200, "applied.example")
	if err := cold.MarkApplied(string(cfg.Key), "new"); err != nil {
		t.Fatal(err)
	}
	request("/redirect/watchcow.nginx/_", 200, "updated.example")

	lister.containers[0].Labels = labels
	request("/redirect/custom.redis/admin", 409, "多个容器")
	request("/redirect/watchcow.nginx/_", 404, "App not found")
	lister.err = errors.New("Docker is offline")
	wList := httptest.NewRecorder()
	router.ServeHTTP(wList, httptest.NewRequest("GET", "/containers", nil))
	if wList.Code != 503 || wList.Header().Get("X-WatchCow-Retryable") != "1" || !strings.Contains(wList.Body.String(), "正在重试") {
		t.Fatalf("/containers offline: status=%d header=%q body=%q", wList.Code, wList.Header().Get("X-WatchCow-Retryable"), wList.Body.String())
	}
	wForm := httptest.NewRecorder()
	router.ServeHTTP(wForm, httptest.NewRequest("POST", "/containers/abc123456789", nil))
	if wForm.Code != 503 || wForm.Header().Get("X-WatchCow-Retryable") != "" || wForm.Header().Get("HX-Retarget") != "#form-message" || wForm.Header().Get("HX-Reswap") != "innerHTML" || !strings.Contains(wForm.Body.String(), "请稍后重试") {
		t.Fatalf("POST /containers/{id} offline should not mark retryable swap: status=%d header=%q", wForm.Code, wForm.Header().Get("X-WatchCow-Retryable"))
	}
	request("/redirect/custom.redis/admin", 503, "请稍后重试")
	lister.err = nil
	lister.containers = nil
	request("/containers", 200, "未找到容器")
}

func TestCorruptStorageFallbackKeepsDashboardAndLabelRedirectsWorking(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TRIM_PKGETC", tmpDir)
	if err := os.WriteFile(filepath.Join(tmpDir, "dashboard.gob"), []byte("corrupt gob data"), 0600); err != nil {
		t.Fatal(err)
	}
	storage, err := NewDashboardStorage()
	if err != nil {
		t.Fatal(err)
	}
	h, _, _ := setupTestHandler(t)
	h.storage = storage
	lister := h.lister.(*mockContainerLister)
	lister.containers[1].Labels["watchcow.appname"] = "custom.redis"
	lister.containers[1].Labels["watchcow.admin.redirect"] = "https://label.example"
	router := NewRouter(NewRedirectHandler(h.ResolveRedirectApp), h)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/containers", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "nginx") {
		t.Fatalf("corrupt dashboard.gob broke /containers: status=%d", w.Code)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/redirect/custom.redis/admin", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "label.example") {
		t.Fatalf("corrupt dashboard.gob broke label redirect: status=%d", w.Code)
	}
	req := httptest.NewRequest("POST", "/containers/abc123", strings.NewReader("entry_port=8080"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != 500 || w.Header().Get("HX-Retarget") != "#form-message" || !strings.Contains(w.Body.String(), "暂停写入") {
		t.Fatalf("save did not report read-only mode: %d %s", w.Code, w.Body)
	}
	if err := storage.Delete("unknown"); !errors.Is(err, errStorageReadOnly) {
		t.Fatalf("delete bypassed read-only mode: %v", err)
	}
	data, err := os.ReadFile(storage.filePath)
	if err != nil || string(data) != "corrupt gob data" || len(storage.List()) != 0 {
		t.Fatalf("save mutated the broken store: data=%q err=%v", data, err)
	}
}

func TestStoppedContainerLegacyRedirect(t *testing.T) {
	h, storage, _ := setupTestHandler(t)
	c := &h.lister.(*mockContainerLister).containers[0]
	c.State = "exited"
	c.IdentityPorts = map[string]string{"80/tcp": "8080"}
	c.LegacyPortOptions = map[string][]string{"80": {"8080"}}
	if err := storage.Set(&StoredConfig{Key: "nginx:alpine|80:8080", AppName: "watchcow.nginx", Entries: []StoredEntry{{Redirect: "https://legacy.example"}}}); err != nil {
		t.Fatal(err)
	}
	resolve := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		NewRouter(NewRedirectHandler(h.ResolveRedirectApp), h).ServeHTTP(w, httptest.NewRequest("GET", "/redirect/watchcow.nginx/_", nil))
		if w.Code != want || (want == 200 && !strings.Contains(w.Body.String(), "legacy.example")) {
			t.Fatalf("legacy redirect returned %d, want %d: %s", w.Code, want, w.Body)
		}
	}
	resolve(200)
	c.PortsIncomplete = true
	c.IdentityPorts, c.Ports, c.LegacyPortOptions = map[string]string{}, nil, nil
	resolve(409)
	containers, err := h.listContainers(context.Background())
	if err != nil || !containers[0].LegacyConfigConflict || containers[0].HasStoredConfig {
		t.Fatalf("unresolved configuration not protected: %+v, %v", containers, err)
	}
}

func TestUnresolvedAppsSkipLiveAndDeletingConfigs(t *testing.T) {
	h, storage, _ := setupTestHandler(t)
	lister := h.lister.(*mockContainerLister)
	lister.containers = append(lister.containers, docker.ContainerInfo{
		ID: "old123", Name: "old", Image: "nginx:alpine", State: "exited",
		IdentityPorts: map[string]string{}, PortsIncomplete: true, Labels: map[string]string{},
	})
	for _, cfg := range []*StoredConfig{
		// Exact identity of the running nginx container: never the stopped one's.
		{Key: "nginx:alpine|80:8080", AppName: "watchcow.nginx", Entries: []StoredEntry{{Redirect: "https://live.example"}}},
		{Key: "nginx:alpine|80:9090", AppName: "watchcow.legacy", Entries: []StoredEntry{{Redirect: "https://legacy.example"}}},
		{Key: "nginx:alpine|80:7070", AppName: "watchcow.gone", Deleting: true},
	} {
		if err := storage.Set(cfg); err != nil {
			t.Fatal(err)
		}
	}

	containers, err := h.listContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range containers {
		if c.Name == "old" && (len(c.UnresolvedApps) != 1 || c.UnresolvedApps[0] != "watchcow.legacy" || !c.LegacyConfigConflict) {
			t.Fatalf("unexpected unresolved apps for stopped container: %+v", c)
		}
	}

	router := NewRouter(NewRedirectHandler(h.ResolveRedirectApp), h)
	for path, want := range map[string]int{
		"/redirect/watchcow.nginx/_":  http.StatusOK,
		"/redirect/watchcow.legacy/_": http.StatusConflict,
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Fatalf("%s returned %d, want %d: %s", path, w.Code, want, w.Body)
		}
	}
}
