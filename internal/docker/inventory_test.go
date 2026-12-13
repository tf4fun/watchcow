package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"watchcow/internal/app"
)

type inventoryTransport func(*http.Request) (*http.Response, error)

func (f inventoryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestReconcilerDiscoversContainersWithoutStartEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		responses := make(chan []container.Summary, 1)
		cli, err := client.New(client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{
			Transport: inventoryTransport(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/containers/json") || req.URL.Query().Get("all") != "1" {
					t.Errorf("unexpected Docker request: %v", req.URL)
				}
				rows := <-responses
				if rows == nil {
					return nil, errors.New("daemon starting")
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(rec).Encode(rows); err != nil {
					return nil, err
				}
				return rec.Result(), nil
			}),
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()

		web := container.Summary{
			ID: "abc", Names: []string{"/web"}, Image: "web", State: "running",
			Labels: map[string]string{"watchcow.enable": "true", "watchcow.redirect": "https://web.example"},
		}
		notes := container.Summary{ID: "def", Names: []string{"/notes"}, Image: "notes", State: "running"}
		installer := &fakeAppInstaller{installedApps: map[string]bool{"watchcow.web": true, "watchcow.notes": true}}
		m := &Monitor{
			cli: cli, installer: installer, registry: app.NewRegistry(), opQueue: make(chan *AppOperation, 8),
			labelRevisions: map[string]string{"watchcow.web": labelRevisionForState(containerStateFromSummary(web))},
			labelOwners:    map[string]string{"web": "watchcow.web"},
			configProvider: mapConfigProvider{"notes|@notes": {
				Key: "notes|@notes", AppName: "watchcow.notes", Entries: []StoredEntry{{Redirect: "https://notes.example"}},
			}},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		responses <- nil // Docker unavailable on the immediate startup scan.
		go m.runReconciler(ctx)
		synctest.Wait()
		if len(responses) != 0 {
			t.Fatal("initial scan did not run at startup")
		}
		tick := func(rows []container.Summary) {
			responses <- rows
			time.Sleep(15 * time.Second)
			synctest.Wait()
			for len(m.opQueue) > 0 {
				m.runOperation(ctx, <-m.opQueue)
			}
		}

		tick([]container.Summary{}) // A successful empty list must not uninstall the old packages.
		tick([]container.Summary{web})
		rows := []container.Summary{web, notes}
		tick(rows)
		for _, name := range []string{"watchcow.web", "watchcow.notes"} {
			if state := m.registry.Get(name); state == nil || state.Status != app.StatusRunning {
				t.Fatalf("package %s was not started: %+v", name, state)
			}
		}

		for range 4 {
			tick(rows)
		}
		if !m.inventoryReady.Load() {
			t.Fatal("inventory never became authoritative")
		}
		// Changes must still be picked up after the initial inventory was accepted.
		rows = append(rows, container.Summary{ID: "ghi", Names: []string{"/other"}, State: "running"})
		tick(rows)
		if _, ok := m.containers.Load("ghi"); !ok {
			t.Fatal("worker did not discover container after a missed event")
		}
		tick(nil)
		tick([]container.Summary{})
		if len(installer.startCalls) != 2 || installer.installCalls != 0 || len(installer.uninstallCalls) != 0 {
			t.Fatalf("unexpected package operations: starts=%v installs=%d uninstalls=%v", installer.startCalls, installer.installCalls, installer.uninstallCalls)
		}
		for range 4 {
			tick([]container.Summary{})
		}
		if len(installer.uninstallCalls) != 2 {
			t.Fatalf("confirmed empty inventory did not clean up: %v", installer.uninstallCalls)
		}
	})
}

func TestListAllContainersReadsDockerBeforeMonitorStarts(t *testing.T) {
	body := "[]"
	cli, err := client.New(client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{
		Transport: inventoryTransport(func(req *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(req.URL.Path, "/containers/json") || req.URL.Query().Get("all") != "1" {
				t.Fatalf("unexpected request %v", req.URL)
			}
			if body == "" {
				return nil, errors.New("offline")
			}
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			rec.WriteString(body)
			return rec.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := &Monitor{cli: cli}
	m.containers.Store("stale", &ContainerState{ContainerID: "stale"})
	ctx := context.Background()
	if list, err := m.ListAllContainers(ctx); err != nil || len(list) != 0 {
		t.Fatalf("stale inventory leaked into list: %v, %v", list, err)
	}
	body = `[{"Id":"1234567890123456","Names":["/dns"],"Image":"dns:test","State":"exited","Labels":{"watchcow.enable":"true"},"Ports":[{"PrivatePort":53,"PublicPort":1053,"Type":"tcp"},{"PrivatePort":53,"PublicPort":2053,"Type":"udp"}]}]`
	list, err := m.ListAllContainers(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("direct Docker read: %v, %v", list, err)
	}
	c := list[0]
	if c.ID != "123456789012" || c.Name != "dns" || c.State != "exited" || c.Ports["53"] != "1053" || c.IdentityPorts["53/udp"] != "2053" || c.Labels["watchcow.enable"] != "true" {
		t.Fatalf("unexpected container data: %+v", c)
	}
	body = ""
	if _, err := m.ListAllContainers(ctx); err == nil {
		t.Fatal("offline Docker was reported as an empty inventory")
	}
}

type migrateTrackingConfigProvider struct {
	mapConfigProvider
	migrations []string
}

func (p *migrateTrackingConfigProvider) MigrateLegacy(oldKey, newKey string) (*StoredConfig, error) {
	p.migrations = append(p.migrations, oldKey+"->"+newKey)
	return p.mapConfigProvider.MigrateLegacy(oldKey, newKey)
}

func TestScanContainersPreservesStoppedContainerPortsAndSkipsMigration(t *testing.T) {
	var rows []container.Summary
	redisInspect := `{"HostConfig":{"PortBindings":{"6379/tcp":[{"HostPort":"16379"}]}}}`
	cli, err := client.New(client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{
		Transport: inventoryTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(req.URL.Path, "/red123456789abcdef/json") {
				if redisInspect == "" {
					return nil, errors.New("inspect unavailable")
				}
				rec.WriteString(redisInspect)
				return rec.Result(), nil
			}
			if strings.HasSuffix(req.URL.Path, "/web123456789abcdef/json") {
				rec.WriteString(`{"HostConfig":{"PortBindings":{"80/tcp":[{"HostPort":"8080"}]}}}`)
				return rec.Result(), nil
			}
			if strings.HasSuffix(req.URL.Path, "/cld123456789abcdef/json") {
				rec.WriteString(`{"HostConfig":{}}`)
				return rec.Result(), nil
			}
			if err := json.NewEncoder(rec).Encode(rows); err != nil {
				return nil, err
			}
			return rec.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	provider := &migrateTrackingConfigProvider{
		mapConfigProvider: mapConfigProvider{
			"nginx:alpine|@web;80/tcp:8080": {
				Key: "nginx:alpine|@web;80/tcp:8080", AppName: "watchcow.web",
				Entries: []StoredEntry{{Port: "8080"}},
			},
			"redis:alpine|6379:16379": {
				Key: "redis:alpine|6379:16379", AppName: "watchcow.redis",
				Entries: []StoredEntry{{Port: "16379"}},
			},
			"nginx:alpine|@cold;80/tcp:9090": {
				Key: "nginx:alpine|@cold;80/tcp:9090", AppName: "watchcow.cold",
				Entries: []StoredEntry{{Port: "9090"}},
			},
		},
	}
	installer := &fakeAppInstaller{installedApps: map[string]bool{
		"watchcow.web": true, "watchcow.redis": true, "watchcow.cold": true,
	}}
	m := &Monitor{
		cli: cli, installer: installer, registry: app.NewRegistry(), opQueue: make(chan *AppOperation, 16),
		configProvider:       provider,
		confirmRemovalsAfter: time.Now().Add(-time.Second),
	}
	m.containers.Store("web123456789", &ContainerState{
		ContainerID: "web123456789", ContainerName: "web", Image: "nginx:alpine", State: "running",
		Ports: map[string]string{"80/tcp": "8080"}, WebPorts: map[string]string{"80": "8080"},
		LegacyPortOptions: map[string][]string{"80": {"8080"}},
		AppName:           "watchcow.web", Installed: true,
	})
	m.registry.Register(&app.App{AppName: "watchcow.web", Status: app.StatusStopped})
	m.registry.Register(&app.App{AppName: "watchcow.redis", Status: app.StatusStopped})

	// Docker ContainerList omits Ports for exited containers.
	rows = []container.Summary{
		{ID: "web123456789abcdef", Names: []string{"/web"}, Image: "nginx:alpine", State: "exited"},
		{ID: "red123456789abcdef", Names: []string{"/redis"}, Image: "redis:alpine", State: "exited"},
		{ID: "cld123456789abcdef", Names: []string{"/cold"}, Image: "nginx:alpine", State: "exited"},
	}

	ctx := context.Background()
	list, err := m.ListAllContainers(ctx)
	if err != nil || len(list) != 3 || list[1].IdentityPorts["6379/tcp"] != "16379" || !MatchesCompatibleContainerKey("redis:alpine|6379:16379", list[1].Image, list[1].IdentityPorts, list[1].LegacyPortOptions) {
		t.Fatalf("cold live lookup lost legacy redis identity: %+v, %v", list, err)
	}
	m.scanContainers(ctx)
	for len(m.opQueue) > 0 {
		m.runOperation(ctx, <-m.opQueue)
	}

	if len(provider.migrations) != 0 {
		t.Fatalf("stopped containers triggered MigrateLegacy: %v", provider.migrations)
	}
	if len(installer.uninstallCalls) != 0 {
		t.Fatalf("stopped containers were uninstalled as orphans: %v", installer.uninstallCalls)
	}
	v, _ := m.containers.Load("web123456789")
	if got := v.(*ContainerState).Ports["80/tcp"]; got != "8080" {
		t.Fatalf("web stopped ports were wiped: %+v", v.(*ContainerState).Ports)
	}
	v, _ = m.containers.Load("red123456789")
	if got := v.(*ContainerState).Ports["6379/tcp"]; got != "16379" {
		t.Fatalf("redis stopped ports were wiped: %+v", v.(*ContainerState).Ports)
	}
	if !m.inventoryReady.Load() || !m.appHasActiveDesiredOwner("watchcow.redis") {
		t.Fatal("completed cold scan lost the stopped container's application")
	}

	// Docker can release a dynamically assigned port on stop. Never invent a
	// host port or infer that the legacy app may be removed from this row.
	// Bindings are fixed per container, so model a recreated container by
	// dropping what was cached for the old one.
	m.details = nil
	redisInspect = `{"HostConfig":{"PortBindings":{"6379/tcp":[{"HostPort":"0"}]}}}`
	list, err = m.ListAllContainers(ctx)
	if err != nil || !list[1].PortsIncomplete || len(list[1].Ports) != 0 {
		t.Fatalf("dynamic binding reported as fixed: %+v, %v", list, err)
	}
	m.scanContainers(ctx)
	if len(m.opQueue) != 0 || !m.appHasActiveDesiredOwner("watchcow.redis") {
		t.Fatal("unresolved dynamic port scheduled orphan cleanup")
	}

	m.details = nil
	redisInspect = ""
	if _, err := m.ListAllContainers(ctx); err == nil {
		t.Fatal("inspect failure silently accepted in live lookup")
	}
	m.scanContainers(ctx)
	if m.inventoryReady.Load() || len(m.opQueue) != 0 {
		t.Fatal("incomplete scan allowed removals")
	}
}

func TestScanContainersDoesNotDriftFromInspectNetworkOrImageDigest(t *testing.T) {
	summary := container.Summary{
		ID: "abc123456789abcdef", Names: []string{"/app"}, Image: "sha256:deadbeef", State: "running",
		Labels: map[string]string{"watchcow.enable": "true", "watchcow.service_port": "8080"},
	}
	summary.HostConfig.NetworkMode = "default"
	inspects := 0
	cli, err := client.New(client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{
		Transport: inventoryTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(req.URL.Path, "/abc123456789abcdef/json") {
				inspects++
				rec.WriteString(`{"Config":{"Image":"nginx:latest"},"HostConfig":{"NetworkMode":"default"},` +
					`"NetworkSettings":{"Ports":{"80/tcp":[{"HostPort":"8080"}]}}}`)
				return rec.Result(), nil
			}
			if err := json.NewEncoder(rec).Encode([]container.Summary{summary}); err != nil {
				return nil, err
			}
			return rec.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	initial := &ContainerState{
		ContainerID: "abc123456789", ContainerName: "app", Image: "nginx:latest", State: "running",
		NetworkMode: "bridge",
		Labels:      map[string]string{"watchcow.enable": "true", "watchcow.service_port": "8080"},
		AppName:     "watchcow.app", Installed: true,
	}
	installer := &fakeAppInstaller{installedApps: map[string]bool{"watchcow.app": true}}
	m := &Monitor{
		cli: cli, installer: installer, registry: app.NewRegistry(), opQueue: make(chan *AppOperation, 8),
		labelRevisions:       map[string]string{"watchcow.app": labelRevisionForState(initial)},
		labelOwners:          map[string]string{"app": "watchcow.app"},
		confirmRemovalsAfter: time.Now().Add(-time.Second),
	}
	m.containers.Store(initial.ContainerID, initial)
	m.registry.Register(&app.App{AppName: "watchcow.app", Status: app.StatusRunning})

	m.scanContainers(context.Background())

	if len(m.opQueue) != 0 {
		t.Fatalf("expected no reinstall queued on digest/default-network scan, got %d ops", len(m.opQueue))
	}
	v, _ := m.containers.Load(initial.ContainerID)
	got := v.(*ContainerState)
	if got.Image != "nginx:latest" || got.NetworkMode != "bridge" {
		t.Fatalf("scan drifted state: image=%q networkMode=%q", got.Image, got.NetworkMode)
	}
	if !m.inventoryReady.Load() {
		t.Fatal("scan did not complete")
	}

	// The dashboard must derive the same identity as the worker, and the
	// configured image name is read from Docker only once per container.
	list, err := m.ListAllContainers(context.Background())
	if err != nil || len(list) != 1 || list[0].Image != "nginx:latest" {
		t.Fatalf("dashboard image differs from worker: %+v, %v", list, err)
	}
	if inspects != 1 {
		t.Fatalf("configured image inspected %d times, want 1", inspects)
	}
}

func TestListContainerStatesSkipsRemovedContainersAndCachesBindings(t *testing.T) {
	rows := []container.Summary{
		{ID: "gone123456789abcd", Names: []string{"/gone"}, Image: "redis:alpine", State: "exited"},
		{ID: "keep123456789abcd", Names: []string{"/keep"}, Image: "nginx:alpine", State: "exited"},
	}
	inspects := map[string]int{}
	cli, err := client.New(client.WithAPIVersion("1.52"), client.WithHTTPClient(&http.Client{
		Transport: inventoryTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(req.URL.Path, "/gone123456789abcd/json"):
				inspects["gone"]++
				rec.WriteHeader(http.StatusNotFound)
				rec.WriteString(`{"message":"No such container: gone123456789abcd"}`)
			case strings.HasSuffix(req.URL.Path, "/keep123456789abcd/json"):
				inspects["keep"]++
				rec.WriteString(`{"Config":{"Image":"nginx:alpine"},"HostConfig":{"PortBindings":{"80/tcp":[{"HostPort":"8080"}]}}}`)
			default:
				if err := json.NewEncoder(rec).Encode(rows); err != nil {
					return nil, err
				}
			}
			return rec.Result(), nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	m := &Monitor{
		cli: cli, registry: app.NewRegistry(), opQueue: make(chan *AppOperation, 8),
		confirmRemovalsAfter: time.Now().Add(-time.Second),
	}
	m.containers.Store("gone12345678", &ContainerState{ContainerID: "gone12345678", ContainerName: "gone", State: "exited"})
	ctx := context.Background()

	// A container removed between ContainerList and ContainerInspect is simply
	// gone; it must not fail the dashboard or block the scan.
	list, err := m.ListAllContainers(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "keep" || list[0].IdentityPorts["80/tcp"] != "8080" {
		t.Fatalf("removed container broke the snapshot: %+v, %v", list, err)
	}
	m.scanContainers(ctx)
	if !m.inventoryReady.Load() {
		t.Fatal("removed container aborted the scan")
	}
	if v, _ := m.containers.Load("gone12345678"); v.(*ContainerState).State != "destroyed" {
		t.Fatalf("removed container still tracked as %q", v.(*ContainerState).State)
	}

	// Polling must not inspect unchanged stopped containers again.
	for range 3 {
		if _, err := m.ListAllContainers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if inspects["keep"] != 1 {
		t.Fatalf("stopped container inspected %d times, want 1", inspects["keep"])
	}

	// A state change re-reads the bindings; leaving the list drops the cache.
	rows[1].State = "created"
	if _, err := m.ListAllContainers(ctx); err != nil || inspects["keep"] != 2 {
		t.Fatalf("state change did not refresh bindings: inspects=%d err=%v", inspects["keep"], err)
	}
	rows = rows[:1]
	if _, err := m.ListAllContainers(ctx); err != nil {
		t.Fatal(err)
	}
	if len(m.details) != 0 {
		t.Fatalf("details kept for removed containers: %v", m.details)
	}
}
