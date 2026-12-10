package docker

import (
	"context"
	"errors"
	"testing"
	"time"

	"watchcow/internal/app"
)

func TestRetryDelaysGrowQuicklyToOneDay(t *testing.T) {
	if got := retryDelay(1); got != 15*time.Second {
		t.Fatalf("first retry after %v, want 15s", got)
	}
	for n := 2; n <= len(retryDelays); n++ {
		if retryDelay(n) <= retryDelay(n-1) {
			t.Fatalf("delay %d (%v) does not grow past %v", n, retryDelay(n), retryDelay(n-1))
		}
	}
	for _, n := range []int{len(retryDelays), len(retryDelays) + 1, 100} {
		if got := retryDelay(n); got != 24*time.Hour {
			t.Fatalf("retryDelay(%d) = %v, want the 24h cap", n, got)
		}
	}
}

func TestFormatRetryDelay(t *testing.T) {
	for d, want := range map[time.Duration]string{
		15 * time.Second: "15 秒后",
		time.Minute:      "1 分钟后",
		30 * time.Minute: "30 分钟后",
		24 * time.Hour:   "24 小时后",
	} {
		if got := formatRetryDelay(d); got != want {
			t.Errorf("formatRetryDelay(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRetryTrackerBacksOffUntilSuccess(t *testing.T) {
	var tr retryTracker
	now := time.Now()
	if !tr.ready("k", now) {
		t.Fatal("work without failures must be ready")
	}
	if n, d := tr.fail("k", now); n != 1 || d != 15*time.Second {
		t.Fatalf("first failure = (%d, %v)", n, d)
	}
	if tr.ready("k", now.Add(14*time.Second)) || !tr.ready("k", now.Add(15*time.Second)) {
		t.Fatal("first retry must wait exactly 15s")
	}
	if n, d := tr.fail("k", now); n != 2 || d != time.Minute {
		t.Fatalf("second failure = (%d, %v)", n, d)
	}
	if got := tr.succeed("k"); got != 2 {
		t.Fatalf("succeed reported %d failures, want 2", got)
	}
	if got := tr.succeed("k"); got != 0 || !tr.ready("k", now) {
		t.Fatal("success must clear the failures")
	}
}

func TestRetryTrackerSkipsQueuedWork(t *testing.T) {
	var tr retryTracker
	now := time.Now()
	tr.begin("k")
	tr.begin("k")
	if tr.ready("k", now) {
		t.Fatal("queued work must not be queued again")
	}
	tr.end("k")
	if tr.ready("k", now) {
		t.Fatal("work is still queued once")
	}
	tr.end("k")
	if !tr.ready("k", now) {
		t.Fatal("work must be ready after the queued operations ran")
	}
}

func TestPeriodicCheckDoesNotQueueWorkTwice(t *testing.T) {
	monitor := &Monitor{opQueue: make(chan *AppOperation, 4)}
	op := &AppOperation{Type: "stop", ContainerID: "c1"}
	if !monitor.queueReconcileOperation(op) {
		t.Fatal("first periodic stop was not queued")
	}
	if monitor.queueReconcileOperation(&AppOperation{Type: "stop", ContainerID: "c1"}) {
		t.Fatal("periodic check queued a stop that is already queued")
	}
	monitor.runOperation(context.Background(), <-monitor.opQueue)
	if !monitor.queueReconcileOperation(&AppOperation{Type: "stop", ContainerID: "c1"}) {
		t.Fatal("stop must be queueable again after it ran")
	}
}

func TestFailedAppStartWaitsForBackoff(t *testing.T) {
	installer := &fakeAppInstaller{installed: true, startErr: errors.New("appcenter busy")}
	monitor := &Monitor{installer: installer, registry: app.NewRegistry(), opQueue: make(chan *AppOperation, 4)}
	labels := map[string]string{"watchcow.enable": "true", "watchcow.appname": "watchcow.web"}
	monitor.containers.Store("c1", &ContainerState{ContainerID: "c1", ContainerName: "web", State: "running", Labels: labels})

	monitor.processContainerStart(context.Background(), &AppOperation{ContainerID: "c1", ContainerName: "web", Labels: labels})
	if len(installer.startCalls) != 1 {
		t.Fatalf("start calls = %v", installer.startCalls)
	}

	monitor.reconcileContainerLifecycle()
	if len(monitor.opQueue) != 0 {
		t.Fatal("periodic check retried a failed start before its backoff passed")
	}

	// A Docker start event or a saved config starts over.
	monitor.retries.reset(startRetryKey("c1"))
	monitor.reconcileContainerLifecycle()
	if len(monitor.opQueue) != 1 {
		t.Fatalf("queued %d operations after reset, want 1", len(monitor.opQueue))
	}
}

func TestSuccessfulRetryClearsFailures(t *testing.T) {
	installer := &fakeAppInstaller{installed: true, startErr: errors.New("appcenter busy")}
	monitor := &Monitor{installer: installer, registry: app.NewRegistry()}
	monitor.containers.Store("c1", &ContainerState{ContainerID: "c1"})
	op := &AppOperation{ContainerID: "c1", ContainerName: "web", StoredConfig: &StoredConfig{AppName: "watchcow.web"}}

	monitor.processContainerStart(context.Background(), op)
	installer.startErr = nil
	monitor.processContainerStart(context.Background(), op)
	if got := monitor.retries.succeed(startRetryKey("c1")); got != 0 {
		t.Fatalf("failures left after a successful retry: %d", got)
	}
}

func TestFailedOrphanUninstallWaitsForBackoff(t *testing.T) {
	installer := &fakeAppInstaller{
		installedApps: map[string]bool{"watchcow.old": true},
		uninstallErr:  errors.New("appcenter busy"),
	}
	monitor := &Monitor{installer: installer, registry: app.NewRegistry(), opQueue: make(chan *AppOperation, 4)}
	monitor.inventoryReady.Store(true)
	if err := monitor.markPendingUninstall("watchcow.old"); err != nil {
		t.Fatal(err)
	}

	monitor.reconcileRemovalIntents()
	if len(monitor.opQueue) != 1 {
		t.Fatalf("queued %d operations, want the orphan uninstall", len(monitor.opQueue))
	}
	monitor.runOperation(context.Background(), <-monitor.opQueue)
	if len(installer.uninstallCalls) != 1 {
		t.Fatalf("uninstall calls = %v", installer.uninstallCalls)
	}

	monitor.reconcileRemovalIntents()
	if len(monitor.opQueue) != 0 {
		t.Fatal("periodic check retried a failed uninstall before its backoff passed")
	}
}

func TestPeriodicCheckCachesInstalledApps(t *testing.T) {
	installer := &fakeAppInstaller{installedApps: map[string]bool{}}
	monitor := &Monitor{
		installer:      installer,
		registry:       app.NewRegistry(),
		opQueue:        make(chan *AppOperation, 4),
		configProvider: mapConfigProvider{"nginx|80:8080": &StoredConfig{Key: "nginx|80:8080", AppName: "watchcow.gone"}},
	}
	monitor.inventoryReady.Store(true)

	monitor.reconcileRemovalIntents()
	monitor.reconcileRemovalIntents()
	if len(installer.installedChecks) != 1 {
		t.Fatalf("appcenter-cli queried %d times by an unchanged periodic check, want 1", len(installer.installedChecks))
	}

	// Any operation may change what is installed.
	monitor.runOperation(context.Background(), &AppOperation{Type: "stop", ContainerID: "none"})
	monitor.reconcileRemovalIntents()
	if len(installer.installedChecks) != 2 {
		t.Fatalf("cache not refreshed after an operation: %d queries", len(installer.installedChecks))
	}
}

func TestPruneRetriesForgetsRemovedContainers(t *testing.T) {
	monitor := &Monitor{}
	monitor.containers.Store("live", &ContainerState{ContainerID: "live"})
	now := time.Now()
	monitor.retries.fail(startRetryKey("live"), now)
	monitor.retries.fail(startRetryKey("gone"), now)
	monitor.retries.fail(uninstallRetryKey("watchcow.done"), now)

	monitor.pruneRetries()
	if monitor.retries.ready(startRetryKey("live"), now) {
		t.Fatal("failures of an existing container were dropped")
	}
	if !monitor.retries.ready(startRetryKey("gone"), now) || !monitor.retries.ready(uninstallRetryKey("watchcow.done"), now) {
		t.Fatal("stale failures were kept")
	}
}
