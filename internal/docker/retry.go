package docker

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// retryDelays is how long the periodic check waits before retrying an app
// operation after its n-th consecutive failure. The wait grows quickly so a
// failure that does not go away by itself (a bad label, a package fnOS
// rejects) costs a handful of attempts and then about one per day, which
// lets the NAS disks sleep. Docker events and dashboard actions are not
// held back by it; they always run at once.
var retryDelays = []time.Duration{
	15 * time.Second,
	time.Minute,
	5 * time.Minute,
	30 * time.Minute,
	2 * time.Hour,
	6 * time.Hour,
	24 * time.Hour,
}

func retryDelay(failures int) time.Duration {
	if failures < 1 {
		return 0
	}
	if failures > len(retryDelays) {
		return retryDelays[len(retryDelays)-1]
	}
	return retryDelays[failures-1]
}

type retryState struct {
	failures int       // consecutive failures
	next     time.Time // earliest time the periodic check may retry
}

// retryTracker remembers, per piece of work, consecutive failures and
// whether an operation for it is already queued. It lives in memory only:
// after a restart every operation gets a fresh first attempt. The zero value
// is ready to use.
type retryTracker struct {
	mu       sync.Mutex
	states   map[string]*retryState
	inflight map[string]int
}

// fail records a failure and returns the number of consecutive failures and
// the wait before the next periodic retry.
func (t *retryTracker) fail(key string, now time.Time) (int, time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.states == nil {
		t.states = make(map[string]*retryState)
	}
	st := t.states[key]
	if st == nil {
		st = &retryState{}
		t.states[key] = st
	}
	st.failures++
	delay := retryDelay(st.failures)
	st.next = now.Add(delay)
	return st.failures, delay
}

// succeed forgets the failures of key and returns how many there were.
func (t *retryTracker) succeed(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.states[key]
	if st == nil {
		return 0
	}
	delete(t.states, key)
	return st.failures
}

// reset forgets failures without reporting a recovery, e.g. when the user or
// Docker started the work over.
func (t *retryTracker) reset(keys ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, key := range keys {
		delete(t.states, key)
	}
}

// ready reports whether the periodic check may queue work for key: nothing
// for it is queued and its backoff, if any, has passed.
func (t *retryTracker) ready(key string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inflight[key] > 0 {
		return false
	}
	st := t.states[key]
	return st == nil || !now.Before(st.next)
}

func (t *retryTracker) begin(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inflight == nil {
		t.inflight = make(map[string]int)
	}
	t.inflight[key]++
}

func (t *retryTracker) end(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inflight[key] <= 1 {
		delete(t.inflight, key)
		return
	}
	t.inflight[key]--
}

// prune drops failure records that keep reports as no longer relevant, e.g.
// those of removed containers.
func (t *retryTracker) prune(keep func(key string) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.states {
		if !keep(key) {
			delete(t.states, key)
		}
	}
}

const (
	startRetryPrefix     = "start:"
	stopRetryPrefix      = "stop:"
	destroyRetryPrefix   = "destroy:"
	uninstallRetryPrefix = "uninstall:"
)

// startRetryKey covers bringing up the app of a running container: package
// generation, installation and appcenter start. A recreated container has a
// new ID and therefore starts without failures.
func startRetryKey(containerID string) string { return startRetryPrefix + containerID }

func stopRetryKey(containerID string) string { return stopRetryPrefix + containerID }

func uninstallRetryKey(appName string) string { return uninstallRetryPrefix + appName }

// operationRetryKey maps a queued operation to the work it performs.
func operationRetryKey(op *AppOperation) string {
	switch op.Type {
	case "container_start", "dashboard_install", "dashboard_reinstall":
		return startRetryKey(op.ContainerID)
	case "stop":
		return stopRetryKey(op.ContainerID)
	case "destroy":
		return destroyRetryPrefix + op.ContainerID
	case "dashboard_uninstall", "orphan_uninstall":
		return uninstallRetryKey(op.AppName)
	}
	return ""
}

// formatRetryDelay renders a wait such as "15 秒后" or "2 小时后".
func formatRetryDelay(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return fmt.Sprintf("%d 小时后", d/time.Hour)
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%d 分钟后", d/time.Minute)
	default:
		return fmt.Sprintf("%d 秒后", d/time.Second)
	}
}

// operationFailed logs a failed app operation with its error, how many times
// in a row it has failed and when the periodic check will try again.
func (m *Monitor) operationFailed(key string, level slog.Level, msg string, err error, args ...any) {
	failures, delay := m.retries.fail(key, time.Now())
	if err != nil {
		args = append(args, "error", err)
	}
	args = append(args, "failures", failures, "retry_in", formatRetryDelay(delay))
	slog.Log(context.Background(), level, msg, args...)
}

// operationSucceeded clears the failures of key and, if there were any, logs
// that the retry worked.
func (m *Monitor) operationSucceeded(key string, args ...any) {
	if failures := m.retries.succeed(key); failures > 0 {
		slog.Info("重试成功，已恢复正常", append(args, "failures", failures)...)
	}
}

// queueReconcileOperation queues work found by the periodic check unless the
// same work is already queued or still waiting out its backoff.
func (m *Monitor) queueReconcileOperation(op *AppOperation) bool {
	if key := operationRetryKey(op); key != "" && !m.retries.ready(key, time.Now()) {
		return false
	}
	return m.queueOperation(op)
}

// pruneRetries forgets failures of containers that no longer exist and of
// uninstalls that are no longer pending.
func (m *Monitor) pruneRetries() {
	m.retries.prune(func(key string) bool {
		if appName, ok := strings.CutPrefix(key, uninstallRetryPrefix); ok {
			return m.isPendingUninstall(appName) || m.hasDeletingConfig(appName)
		}
		for _, prefix := range []string{startRetryPrefix, stopRetryPrefix, destroyRetryPrefix} {
			if containerID, ok := strings.CutPrefix(key, prefix); ok {
				_, exists := m.containers.Load(containerID)
				return exists
			}
		}
		return false
	})
}

func (m *Monitor) hasDeletingConfig(appName string) bool {
	if m.configProvider == nil {
		return false
	}
	for _, match := range m.configProvider.GetDeletingConfigs() {
		if match.Config != nil && match.Config.AppName == appName {
			return true
		}
	}
	return false
}
