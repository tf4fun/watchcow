package docker

import (
	"context"
	"log/slog"
	"strings"

	"github.com/docker/docker/api/types/events"

	"watchcow/internal/eventlog"
)

// dockerEventDescription describes how a container event appears in the log.
type dockerEventDescription struct {
	Level   slog.Level
	Message string
}

// describeDockerEvent maps a Docker container event to a log level and a
// readable message. ok is false for events that should not be logged
// (exec_* events fire on every health check and would drown the log).
func describeDockerEvent(event events.Message) (desc dockerEventDescription, action string, ok bool) {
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
		desc.Message = "容器已停止"
	case "restart":
		desc.Message = "容器已重启"
	case "kill":
		desc.Message = "容器收到终止信号"
	case "die":
		code := event.Actor.Attributes["exitCode"]
		if code != "" && code != "0" {
			desc.Level = slog.LevelWarn
			desc.Message = "容器异常退出 (退出码 " + code + ")"
		} else {
			desc.Message = "容器已退出"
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

// logDockerEvent records a Docker event in the run log.
func logDockerEvent(event events.Message) {
	desc, action, ok := describeDockerEvent(event)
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
