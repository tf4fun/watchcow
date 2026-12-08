package docker

import (
	"log/slog"
	"testing"

	"github.com/docker/docker/api/types/events"
)

func eventMessage(action string, attrs map[string]string) events.Message {
	return events.Message{
		Action: events.Action(action),
		Actor:  events.Actor{ID: "0123456789abcdef", Attributes: attrs},
	}
}

func TestDescribeDockerEvent(t *testing.T) {
	tests := []struct {
		name    string
		event   events.Message
		wantOK  bool
		level   slog.Level
		message string
		action  string
	}{
		{"start", eventMessage("start", nil), true, slog.LevelInfo, "容器已启动", "start"},
		{"clean exit", eventMessage("die", map[string]string{"exitCode": "0"}), true, slog.LevelInfo, "容器已退出", "die"},
		{"crash", eventMessage("die", map[string]string{"exitCode": "137"}), true, slog.LevelWarn, "容器异常退出 (退出码 137)", "die"},
		{"oom", eventMessage("oom", nil), true, slog.LevelWarn, "容器内存溢出 (OOM)", "oom"},
		{"unhealthy", eventMessage("health_status: unhealthy", nil), true, slog.LevelWarn, "容器健康状态变化", "health_status"},
		{"healthy", eventMessage("health_status: healthy", nil), true, slog.LevelInfo, "容器健康状态变化", "health_status"},
		{"exec is skipped", eventMessage("exec_start: sh -c true", nil), false, 0, "", "exec_start"},
		{"attach is debug", eventMessage("attach", nil), true, slog.LevelDebug, "容器事件: attach", "attach"},
		{"unknown", eventMessage("weird", nil), true, slog.LevelInfo, "容器事件: weird", "weird"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desc, action, ok := describeDockerEvent(tt.event)
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if action != tt.action {
				t.Fatalf("action = %q, want %q", action, tt.action)
			}
			if !ok {
				return
			}
			if desc.Level != tt.level || desc.Message != tt.message {
				t.Fatalf("got (%v, %q), want (%v, %q)", desc.Level, desc.Message, tt.level, tt.message)
			}
		})
	}
}
