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
		go m.runReconciler(ctx)
		synctest.Wait()
		tick := func(rows []container.Summary) {
			responses <- rows
			time.Sleep(15 * time.Second)
			synctest.Wait()
			for len(m.opQueue) > 0 {
				m.runOperation(ctx, <-m.opQueue)
			}
		}

		tick(nil)                   // Docker unavailable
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
