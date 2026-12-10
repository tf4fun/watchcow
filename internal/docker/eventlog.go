package docker

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"

	"watchcow/internal/eventlog"
)

// stopRequestWindow is how long after a kill event (sent by docker stop,
// docker kill, docker restart and compose down) a non-zero exit is treated
// as requested rather than as a crash.
const stopRequestWindow = 2 * time.Minute

type killSignalKind int

const (
	killOther killSignalKind = iota // a signal that does not stop the container
	killStop                        // a graceful stop signal (docker stop)
	killForce                       // SIGKILL (stop timeout or docker kill)
)

// killKind classifies the signal attribute of a kill event. Docker reports
// it as a number; names are accepted too. An empty value is treated as a
// stop because the signal is unknown.
func killKind(signal string) killSignalKind {
	switch signal {
	case "", "15", "SIGTERM", "2", "SIGINT", "3", "SIGQUIT":
		return killStop
	case "9", "SIGKILL":
		return killForce
	}
	return killOther
}

// drivesAppLifecycle reports whether handleDockerEvent acts on the event.
func drivesAppLifecycle(action events.Action) bool {
	switch action {
	case "start", "stop", "die", "destroy":
		return true
	}
	return false
}

// dockerEventDescription describes how a container event appears in the log.
type dockerEventDescription struct {
	Level   slog.Level
	Message string
}

// describeDockerEvent maps a Docker container event to a log level and a
// readable message. stopRequested tells whether a die event follows a kill
// event for the same container. ok is false for events that should not be
// logged (exec_* events fire on every health check and would drown the log).
func describeDockerEvent(event events.Message, stopRequested bool) (desc dockerEventDescription, action string, ok bool) {
	// Some actions carry a suffix, e.g. "exec_start: sh -c ..." or "health_status: healthy".
	action = string(event.Action)
	detail := ""
	if i := strings.Index(action, ":"); i >= 0 {
		detail = strings.TrimSpace(action[i+1:])
		action = action[:i]
	}
	if strings.HasPrefix(action, "exec_") {
		return desc, action, false
	}

	desc = dockerEventDescription{Level: slog.LevelInfo}
	switch action {
	case "create":
		desc.Message = "容器已创建"
	case "start":
		desc.Message = "容器已启动"
	case "stop":
		// Sent when a docker stop request returns, in no fixed order with
		// die. die already reports the exit, so this one is detail only.
		desc.Level = slog.LevelDebug
		desc.Message = "停止命令已完成"
	case "restart":
		desc.Message = "容器已重启"
	case "kill":
		// docker stop sends SIGTERM (or the image's STOPSIGNAL) and SIGKILL
		// after the timeout; docker kill sends SIGKILL.
		switch killKind(event.Actor.Attributes["signal"]) {
		case killStop:
			desc.Message = "容器正在停止"
		case killForce:
			desc.Message = "容器正在被强制停止"
		default:
			desc.Message = "容器收到信号"
		}
	case "die":
		code := event.Actor.Attributes["exitCode"]
		switch {
		case stopRequested:
			// docker stop ends with 0, 143 (SIGTERM) or 137 (SIGKILL after
			// the timeout); that is the expected outcome, not a crash. The
			// exit code stays visible as an attribute.
			desc.Message = "容器已停止"
		case code == "" || code == "0":
			desc.Message = "容器已退出"
		default:
			desc.Level = slog.LevelWarn
			desc.Message = "容器异常退出 (退出码 " + code + ")"
		}
	case "destroy":
		desc.Message = "容器已删除"
	case "pause":
		desc.Message = "容器已暂停"
	case "unpause":
		desc.Message = "容器已恢复"
	case "rename":
		desc.Message = "容器已重命名"
	case "update":
		desc.Message = "容器配置已更新"
	case "oom":
		desc.Level = slog.LevelWarn
		desc.Message = "容器内存溢出 (OOM)"
	case "health_status":
		desc.Message = "容器健康状态变化"
		if detail == "unhealthy" {
			desc.Level = slog.LevelWarn
		}
	case "attach", "resize", "top", "copy", "export", "commit", "archive-path", "extract-to-dir":
		desc.Level = slog.LevelDebug
		desc.Message = "容器事件: " + action
	default:
		desc.Message = "容器事件: " + action
	}
	return desc, action, true
}

// dockerEventLogger records Docker events in the run log. It remembers recent
// kill events so that the exit following a requested stop is not reported
// as a crash.
type dockerEventLogger struct {
	mu    sync.Mutex
	kills map[string]time.Time // container ID -> time of the last kill event
}

// stopRequested records kill events and, for a die event, reports (and
// forgets) whether the container was asked to stop shortly before.
func (l *dockerEventLogger) stopRequested(event events.Message, now time.Time) bool {
	action, _, _ := strings.Cut(string(event.Action), ":")
	if action != "kill" && action != "die" {
		return false
	}
	id := event.Actor.ID
	if action == "kill" && killKind(event.Actor.Attributes["signal"]) == killOther {
		// e.g. SIGHUP to reload config: the container keeps running.
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if action == "kill" {
		if l.kills == nil {
			l.kills = make(map[string]time.Time)
		}
		for k, t := range l.kills {
			if now.Sub(t) > stopRequestWindow {
				delete(l.kills, k)
			}
		}
		l.kills[id] = now
		return false
	}
	t, ok := l.kills[id]
	delete(l.kills, id)
	return ok && now.Sub(t) <= stopRequestWindow
}

// log records a Docker event in the run log.
func (l *dockerEventLogger) log(event events.Message) {
	desc, action, ok := describeDockerEvent(event, l.stopRequested(event, time.Now()))
	if !ok {
		return
	}

	attrs := []any{
		eventlog.CategoryKey, eventlog.CategoryDocker,
		"event", action,
		"container", event.Actor.Attributes["name"],
	}
	if id := event.Actor.ID; id != "" {
		if len(id) > 12 {
			id = id[:12]
		}
		attrs = append(attrs, "id", id)
	}
	if image := event.Actor.Attributes["image"]; image != "" {
		attrs = append(attrs, "image", image)
	}
	switch action {
	case "die":
		if code := event.Actor.Attributes["exitCode"]; code != "" {
			attrs = append(attrs, "exit_code", code)
		}
	case "kill":
		if sig := event.Actor.Attributes["signal"]; sig != "" {
			attrs = append(attrs, "signal", sig)
		}
	case "rename":
		if old := event.Actor.Attributes["oldName"]; old != "" {
			attrs = append(attrs, "old_name", strings.TrimPrefix(old, "/"))
		}
	case "health_status":
		if i := strings.Index(string(event.Action), ":"); i >= 0 {
			attrs = append(attrs, "status", strings.TrimSpace(string(event.Action)[i+1:]))
		}
	}

	slog.Log(context.Background(), desc.Level, desc.Message, attrs...)
}
