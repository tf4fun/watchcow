package docker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"watchcow/internal/app"
)

// Use the real SDK, including initial version negotiation, with a local transport.
func requestMonitor(t *testing.T, transport inventoryTransport) *Monitor {
	t.Helper()
	t.Setenv(client.EnvOverrideAPIVersion, "")
	cli, err := client.New(client.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return &Monitor{
		cli: cli, apiNegotiation: newAPINegotiation(), registry: app.NewRegistry(),
		stopCh: make(chan struct{}), opQueue: make(chan *AppOperation, 4),
	}
}

func captureDockerLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func TestDockerEventSetupTimeoutAndReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureDockerLogs(t)
		pings, streams := 0, 0
		var writer *io.PipeWriter
		m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
			if err := req.Context().Err(); err != nil {
				return nil, err // SDK may retry a failed HEAD as GET.
			}
			rec := httptest.NewRecorder()
			switch {
			case req.URL.Path == "/_ping":
				pings++
				if pings == 1 {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				rec.Header().Set("Api-Version", "1.51")
			case req.URL.Path == "/v1.51/events":
				streams++
				if streams == 1 {
					<-req.Context().Done() // No response headers.
					return nil, req.Context().Err()
				}
				resp := rec.Result()
				reader, w := io.Pipe()
				context.AfterFunc(req.Context(), func() { w.Close() })
				resp.Body, writer = reader, w
				return resp, nil
			default:
				t.Errorf("event listener made unexpected request: %s", req.URL)
			}
			return rec.Result(), nil
		})
		m.containers.Store("abc", &ContainerState{ContainerID: "abc", State: "running"})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go m.listenToDockerEvents(ctx)
		synctest.Wait()

		// A web request waiting on the first ping must honour its own deadline.
		start := time.Now()
		webCtx, cancelWeb := context.WithTimeout(ctx, time.Second)
		defer cancelWeb()
		if _, err := m.ListAllContainers(webCtx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Fatalf("web request waited %s for API negotiation: %v", time.Since(start), err)
		}

		time.Sleep(2*(dockerConnectTimeout+eventReconnectDelay) - time.Second)
		synctest.Wait()
		if pings != 2 || streams != 2 || writer == nil {
			t.Fatalf("reconnect failed: ping=%d events=%d", pings, streams)
		}
		if strings.Count(logs.String(), "retry_in=") != 2 ||
			!strings.Contains(logs.String(), "协商 Docker API") || !strings.Contains(logs.String(), "订阅超时") {
			t.Fatalf("missing timeout or retry logs: %s", logs)
		}
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if streams != 2 {
			t.Fatal("reconnected an idle but healthy stream")
		}
		if _, err := io.WriteString(writer, `{"Type":"container","Action":"stop","Actor":{"ID":"abc","Attributes":{"name":"web"}}}`+"\n"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		state, _ := m.containers.Load("abc")
		if state.(*ContainerState).State != "exited" {
			t.Fatal("event after idle period was not applied")
		}
	})
}

const runningWeb = `[{"Id":"abc","Names":["/web"],"Image":"example","State":"running","Labels":{"watchcow.enable":"true"}}]`

func TestReconcilerRetriesStalledResponseBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureDockerLogs(t)
		lists := 0
		m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch {
			case req.URL.Path == "/_ping":
				rec.Header().Set("Api-Version", "1.51")
			case strings.HasSuffix(req.URL.Path, "/containers/json"):
				lists++
				if lists == 1 {
					resp := rec.Result()
					reader, writer := io.Pipe()
					context.AfterFunc(req.Context(), func() { writer.CloseWithError(req.Context().Err()) })
					resp.Body = reader
					return resp, nil
				}
				rec.WriteString(runningWeb)
			default:
				t.Errorf("unexpected request: %s", req.URL)
			}
			return rec.Result(), nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go m.runReconciler(ctx)
		synctest.Wait()
		time.Sleep(reconcileInterval)
		synctest.Wait()
		if lists != 2 || len(m.opQueue) != 1 || (<-m.opQueue).ContainerID != "abc" {
			t.Fatalf("next scan did not recover: lists=%d, queued=%d", lists, len(m.opQueue))
		}
		if !strings.Contains(logs.String(), "context deadline exceeded") || !strings.Contains(logs.String(), "重试") {
			t.Fatalf("missing scan failure log: %s", logs)
		}
	})
}

func TestInspectTimeoutReleasesScanAndWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureDockerLogs(t)
		m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch req.URL.Path {
			case "/_ping":
				rec.Header().Set("Api-Version", "1.51")
			case "/v1.51/containers/abc/json":
				<-req.Context().Done()
				return nil, req.Context().Err()
			case "/v1.51/containers/json":
				rec.WriteString(runningWeb)
			default:
				t.Errorf("unexpected request: %s", req.URL)
			}
			return rec.Result(), nil
		})
		ctx := context.Background()
		start := time.Now()
		m.handleDockerEvent(ctx, events.Message{Action: "start", Actor: events.Actor{ID: "abc", Attributes: map[string]string{"name": "web"}}})
		if time.Since(start) != dockerReadTimeout || len(m.opQueue) != 0 {
			t.Fatal("stalled event inspect must time out without applying a partial state")
		}
		m.scanContainers(ctx)
		if len(m.opQueue) != 1 {
			t.Fatal("missed start was not recovered from the scan")
		}
		m.runOperation(ctx, <-m.opQueue)
		if !strings.Contains(logs.String(), "读取启动容器详情失败") || !strings.Contains(logs.String(), "retry_in=") {
			t.Fatalf("missing inspect failure or retry log: %s", logs)
		}
		m.reconcileContainerLifecycle()
		if len(m.opQueue) != 0 {
			t.Fatal("failed package inspect bypassed the retry delay")
		}
		time.Sleep(retryDelay(1))
		m.reconcileContainerLifecycle()
		if len(m.opQueue) != 1 {
			t.Fatal("failed package inspect never retried")
		}
	})
}

func TestLiveReadRetriesWithinRequestDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    time.Duration
		second   time.Duration
		wantTime time.Duration
	}{
		{"first read stalls", time.Minute, 0, dockerReadTimeout / 2},
		{"both slow", 6 * time.Second, 6 * time.Second, 6 * time.Second},
		{"unavailable", time.Minute, time.Minute, dockerReadTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls, canceled atomic.Int32
				m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if req.URL.Path == "/_ping" {
						rec.Header().Set("Api-Version", "1.51")
						return rec.Result(), nil
					}
					delay := tc.first
					if calls.Add(1) == 2 {
						delay = tc.second
					}
					select {
					case <-req.Context().Done():
						canceled.Add(1)
						return nil, req.Context().Err()
					case <-time.After(delay):
					}
					rec.WriteString(runningWeb)
					return rec.Result(), nil
				})
				start := time.Now()
				rows, err := m.ListAllContainers(context.Background())
				synctest.Wait()
				if calls.Load() != 2 || time.Since(start) != tc.wantTime {
					t.Fatalf("calls=%d duration=%s", calls.Load(), time.Since(start))
				}
				if tc.wantTime < dockerReadTimeout {
					if err != nil || len(rows) != 1 || rows[0].ID != "abc" || canceled.Load() != 1 {
						t.Fatalf("live lookup did not recover: %+v, %v", rows, err)
					}
				} else if !errors.Is(err, context.DeadlineExceeded) || rows != nil || canceled.Load() != 2 {
					t.Fatalf("unavailable daemon reported as a valid list: %+v, %v", rows, err)
				}
			})
		})
	}
}

func TestMonitorStopCancelsDockerRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureDockerLogs(t)
		requests := make(chan context.Context, 4)
		m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/_ping" {
				rec := httptest.NewRecorder()
				rec.Header().Set("Api-Version", "1.51")
				return rec.Result(), nil
			}
			requests <- req.Context()
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		m.Start(context.Background())
		synctest.Wait()
		webDone := make(chan error, 1)
		go func() {
			_, err := m.ListAllContainers(context.Background())
			webDone <- err
		}()
		synctest.Wait()
		m.Stop()
		synctest.Wait()
		if len(webDone) != 1 || !errors.Is(<-webDone, context.Canceled) {
			t.Fatal("Stop did not cancel the in-flight web lookup")
		}
		if len(requests) != 3 {
			t.Fatalf("expected one scan, one subscription and one web request, got %d calls", len(requests))
		}
		for range 3 {
			if err := (<-requests).Err(); err != context.Canceled {
				t.Fatalf("ongoing request not canceled by Stop: %v", err)
			}
		}
		time.Sleep(2 * reconcileInterval)
		synctest.Wait()
		if len(requests) != 0 || strings.Contains(logs.String(), "level=WARN") || strings.Contains(logs.String(), "level=ERROR") {
			t.Fatalf("unexpected retry or failure on shutdown: %s", logs)
		}
	})
}

func TestLiveReadRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status, wantCalls int
		cancel            bool
	}{
		{"daemon starting", http.StatusServiceUnavailable, 2, false},
		{"permission denied", http.StatusForbidden, 1, false},
		{"canceled while waiting", http.StatusServiceUnavailable, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					if req.URL.Path == "/_ping" {
						rec.Header().Set("Api-Version", "1.51")
						return rec.Result(), nil
					}
					calls++
					rec.Header().Set("Content-Type", "application/json")
					rec.WriteHeader(tc.status)
					rec.WriteString(`{"message":"daemon error"}`)
					return rec.Result(), nil
				})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(dockerReadRetryDelay/2, cancel)
				}
				_, err := m.ListAllContainers(ctx)
				if err == nil || calls != tc.wantCalls || tc.cancel && !errors.Is(err, context.Canceled) {
					t.Fatalf("calls=%d want=%d, err=%v", calls, tc.wantCalls, err)
				}
			})
		})
	}
}

func TestLiveReadRetriesResetWhileDecoding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if req.URL.Path == "/_ping" {
				rec.Header().Set("Api-Version", "1.51")
				return rec.Result(), nil
			}
			calls++
			if calls == 1 {
				resp := rec.Result()
				reset := &net.OpError{Op: "read", Net: "unix", Err: syscall.ECONNRESET}
				resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("[{"), iotest.ErrReader(reset)))
				return resp, nil
			}
			rec.WriteString(runningWeb)
			return rec.Result(), nil
		})
		rows, err := m.ListAllContainers(context.Background())
		if err != nil || len(rows) != 1 || calls != 2 {
			t.Fatalf("calls=%d rows=%v err=%v", calls, rows, err)
		}
	})
}

func TestStartEventDefersAmbiguousOwnershipUntilScan(t *testing.T) {
	for _, tc := range []struct {
		name, key         string
		shared, immediate bool
	}{
		{"shared legacy key", "web|", true, false},
		{"unique legacy key", "web|", false, false},
		{"different container name", "web|@old", true, false},
		{"exact match", "web|@new", false, true},
		{"same name after image change", "previous|@new", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch req.URL.Path {
				case "/_ping":
					rec.Header().Set("Api-Version", "1.51")
				case "/v1.51/containers/abc/json":
					rec.WriteString(`{"Id":"abc","Name":"/new","Config":{"Image":"web"},"HostConfig":{},"NetworkSettings":{}}`)
				case "/v1.51/containers/json":
					rec.WriteString(`[{"Id":"abc","Names":["/new"],"Image":"web","State":"running"}`)
					if tc.shared {
						rec.WriteString(`,{"Id":"def","Names":["/old"],"Image":"web","State":"running"}`)
					}
					rec.WriteString("]")
				default:
					t.Errorf("unexpected request: %s", req.URL)
				}
				return rec.Result(), nil
			})
			configs := mapConfigProvider{tc.key: {Key: tc.key, AppName: "watchcow.web"}}
			m.configProvider = configs
			ctx := context.Background()
			// Event delivery can resume before the next successful full scan.
			m.handleDockerEvent(ctx, events.Message{Action: "start", Actor: events.Actor{ID: "abc", Attributes: map[string]string{"name": "new"}}})
			if tc.immediate {
				if len(m.opQueue) != 1 || configs["web|@new"] == nil {
					t.Fatal("a config with a matching name should apply immediately")
				}
				return
			}
			// A previously confirmed inventory can also be stale after a
			// disconnection. A destroy event must not trigger a migration.
			m.inventoryReady.Store(true)
			m.containers.Store("unrelated", &ContainerState{ContainerID: "unrelated", State: "destroyed"})
			m.processDestroy(&AppOperation{ContainerID: "unrelated"})
			if len(m.opQueue) != 0 || configs[tc.key] == nil {
				t.Fatal("an event claimed a configuration before the first scan")
			}
			m.scanContainers(ctx)
			if tc.shared {
				if configs[tc.key] == nil || configs["web|@new"] != nil {
					t.Fatal("shared configuration migrated to the wrong container")
				}
				if tc.key == "web|@old" {
					if len(m.opQueue) != 1 || (<-m.opQueue).ContainerID != "def" {
						t.Fatal("scan did not preserve the explicitly named owner")
					}
				} else if len(m.opQueue) != 0 {
					t.Fatal("ambiguous legacy config was applied")
				}
			} else if configs["web|@new"] == nil || len(m.opQueue) != 1 {
				t.Fatal("scan failed to migrate and queue a uniquely owned legacy configuration")
			}
		})
	}
}

func TestLabelOwnershipWaitsForScanAfterSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const shared = `{"watchcow.enable":"true","watchcow.appname":"watchcow.shared"}`
		var writer *io.PipeWriter
		start := time.Now()
		m := requestMonitor(t, func(req *http.Request) (*http.Response, error) {
			if time.Since(start) < eventReconnectDelay {
				return nil, errors.New("daemon starting")
			}
			rec := httptest.NewRecorder()
			switch req.URL.Path {
			case "/_ping":
				rec.Header().Set("Api-Version", "1.51")
			case "/v1.51/events":
				reader, w := io.Pipe()
				writer = w
				context.AfterFunc(req.Context(), func() { w.Close() })
				resp := rec.Result()
				resp.Body = reader
				return resp, nil
			case "/v1.51/containers/new/json":
				rec.WriteString(`{"Config":{"Image":"web","Labels":` + shared + `},"HostConfig":{},"NetworkSettings":{}}`)
			case "/v1.51/containers/json":
				if time.Since(start) >= 2*reconcileInterval {
					rec.WriteHeader(http.StatusInternalServerError)
					rec.WriteString(`{"message":"scan unavailable"}`)
					break
				}
				rec.WriteString(`[{"Id":"new","Names":["/new"],"State":"running","Image":"web","Labels":` + shared +
					`},{"Id":"old","Names":["/old"],"State":"running","Image":"web","Labels":` + shared + `}]`)
			case "/v1.51/containers/other/json":
				rec.WriteString(`{"Config":{"Image":"other","Labels":{"watchcow.enable":"true"}},"HostConfig":{},"NetworkSettings":{}}`)
			default:
				t.Errorf("unexpected request: %s", req.URL)
			}
			return rec.Result(), nil
		})
		installer := &fakeAppInstaller{installed: true, uninstallErr: errors.New("unexpected uninstall")}
		m.installer = installer
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go m.runReconciler(ctx)
		go m.listenToDockerEvents(ctx)
		synctest.Wait()
		time.Sleep(eventReconnectDelay)
		synctest.Wait()
		if writer == nil {
			t.Fatal("event stream did not reconnect")
		}
		sendStart := func(id string) {
			t.Helper()
			_, err := io.WriteString(writer, `{"Type":"container","Action":"start","Actor":{"ID":"`+id+`","Attributes":{"name":"`+id+`"}}}`+"\n")
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		sendStart("new")
		if len(m.opQueue) != 0 {
			t.Fatal("start event claimed a label app before checking all owners")
		}
		time.Sleep(reconcileInterval - eventReconnectDelay)
		synctest.Wait()
		if len(m.opQueue) != 2 {
			t.Fatal("scan did not discover both containers")
		}
		for len(m.opQueue) > 0 {
			m.runOperation(ctx, <-m.opQueue)
		}
		if len(installer.uninstallCalls)+len(installer.startCalls) != 0 {
			t.Fatal("conflicting label owners changed the existing app")
		}
		// Fail the next scan without interrupting the stream. The earlier
		// successful scan still covers the start of this subscription.
		time.Sleep(reconcileInterval)
		synctest.Wait()
		if !m.confirmRemovalsAfter.IsZero() {
			t.Fatal("expected a failed follow-up scan")
		}
		sendStart("other")
		if len(m.opQueue) != 1 || (<-m.opQueue).ContainerID != "other" {
			t.Fatal("normal event handling did not resume after the scan")
		}
	})
}
