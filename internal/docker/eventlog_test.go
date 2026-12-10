package docker

import (
	"log/slog"
	"testing"
	"time"

	"github.com/moby/moby/api/types/events"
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
		stopped bool
		wantOK  bool
		level   slog.Level
		message string
		action  string
	}{
		{"start", eventMessage("start", nil), false, true, slog.LevelInfo, "容器已启动", "start"},
		{"clean exit", eventMessage("die", map[string]string{"exitCode": "0"}), false, true, slog.LevelInfo, "容器已退出", "die"},
		{"crash", eventMessage("die", map[string]string{"exitCode": "137"}), false, true, slog.LevelWarn, "容器异常退出 (退出码 137)", "die"},
		{"requested stop", eventMessage("die", map[string]string{"exitCode": "143"}), true, true, slog.LevelInfo, "容器已停止", "die"},
		{"requested stop clean", eventMessage("die", map[string]string{"exitCode": "0"}), true, true, slog.LevelInfo, "容器已停止", "die"},
		{"stop is debug", eventMessage("stop", nil), false, true, slog.LevelDebug, "停止命令已完成", "stop"},
		{"kill sigterm", eventMessage("kill", map[string]string{"signal": "15"}), false, true, slog.LevelInfo, "容器正在停止", "kill"},
		{"kill sigkill", eventMessage("kill", map[string]string{"signal": "9"}), false, true, slog.LevelInfo, "容器正在被强制停止", "kill"},
		{"kill other signal", eventMessage("kill", map[string]string{"signal": "1"}), false, true, slog.LevelInfo, "容器收到信号", "kill"},
		{"oom", eventMessage("oom", nil), false, true, slog.LevelWarn, "容器内存溢出 (OOM)", "oom"},
		{"unhealthy", eventMessage("health_status: unhealthy", nil), false, true, slog.LevelWarn, "容器健康状态变化", "health_status"},
		{"healthy", eventMessage("health_status: healthy", nil), false, true, slog.LevelInfo, "容器健康状态变化", "health_status"},
		{"exec is skipped", eventMessage("exec_start: sh -c true", nil), false, false, 0, "", "exec_start"},
		{"attach is debug", eventMessage("attach", nil), false, true, slog.LevelDebug, "容器事件: attach", "attach"},
		{"unknown", eventMessage("weird", nil), false, true, slog.LevelInfo, "容器事件: weird", "weird"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desc, action, ok := describeDockerEvent(tt.event, tt.stopped)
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

func TestStopRequestedFollowsKill(t *testing.T) {
	var l dockerEventLogger
	now := time.Now()
	die := eventMessage("die", map[string]string{"exitCode": "143"})

	if l.stopRequested(die, now) {
		t.Fatal("die without a kill must not count as requested")
	}
	l.stopRequested(eventMessage("kill", map[string]string{"signal": "15"}), now)
	if !l.stopRequested(die, now.Add(10*time.Second)) {
		t.Fatal("die shortly after kill should count as requested")
	}
	if l.stopRequested(die, now.Add(11*time.Second)) {
		t.Fatal("a kill must only cover one die event")
	}

	l.stopRequested(eventMessage("kill", nil), now)
	if l.stopRequested(die, now.Add(stopRequestWindow+time.Second)) {
		t.Fatal("die long after kill must not count as requested")
	}

	l.stopRequested(eventMessage("kill", map[string]string{"signal": "1"}), now)
	if l.stopRequested(die, now.Add(time.Second)) {
		t.Fatal("a non-stopping signal such as SIGHUP must not count as a stop request")
	}
}

func TestDrivesAppLifecycle(t *testing.T) {
	for _, action := range []string{"start", "stop", "die", "destroy"} {
		if !drivesAppLifecycle(events.Action(action)) {
			t.Errorf("%s should drive the app lifecycle", action)
		}
	}
	for _, action := range []string{"exec_start: sh -c true", "health_status: healthy", "kill", "create"} {
		if drivesAppLifecycle(events.Action(action)) {
			t.Errorf("%s should not drive the app lifecycle", action)
		}
	}
}
