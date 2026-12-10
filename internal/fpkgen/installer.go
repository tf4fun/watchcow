package fpkgen

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const fallbackInstallVolume = "1"
const installVolumeLabel = "watchcow.install_volume"

// RestoreStoppedAppError means uninstall failed and the app could not be
// restarted, so callers should expose it as installed but stopped.
type RestoreStoppedAppError struct {
	UninstallErr error
	RestoreErr   error
}

func (e *RestoreStoppedAppError) Error() string {
	return fmt.Sprintf("%v; restoring stopped app failed: %v", e.UninstallErr, e.RestoreErr)
}

func (e *RestoreStoppedAppError) Unwrap() error { return e.UninstallErr }

// Installer handles fnOS application installation via appcenter-cli
type Installer struct {
	appcenterCLIPath string
}

// NewInstaller creates a new installer
func NewInstaller() (*Installer, error) {
	// Find appcenter-cli
	cliPath, err := findAppcenterCLI()
	if err != nil {
		return nil, err
	}

	return &Installer{
		appcenterCLIPath: cliPath,
	}, nil
}

// findAppcenterCLI locates the appcenter-cli binary
func findAppcenterCLI() (string, error) {
	// Try common locations on fnOS
	paths := []string{
		"/var/apps/appcenter/target/bin/appcenter-cli",
		"/usr/bin/appcenter-cli",
		"/usr/local/bin/appcenter-cli",
	}

	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			slog.Debug("已找到 appcenter-cli", "path", p)
			return p, nil
		}
	}

	// Try PATH
	path, err := exec.LookPath("appcenter-cli")
	if err == nil {
		slog.Debug("在 PATH 中找到 appcenter-cli", "path", path)
		return path, nil
	}

	// Try using 'which' command as fallback
	whichCmd := exec.Command("which", "appcenter-cli")
	output, err := whichCmd.Output()
	if err == nil {
		p := strings.TrimSpace(string(output))
		if p != "" {
			slog.Debug("通过 which 找到 appcenter-cli", "path", p)
			return p, nil
		}
	}

	return "", fmt.Errorf("appcenter-cli not found in common locations or PATH")
}

// InstallLocal installs an application from local directory
func (i *Installer) InstallLocal(appDir string, labels map[string]string) error {
	slog.Debug("正在通过 appcenter-cli 安装 fnOS 应用", "appDir", appDir)

	volume := i.resolveInstallVolume(manifestAppName(appDir), labels)
	args := []string{"install-local", "--volume", volume}

	cmd := exec.Command(i.appcenterCLIPath, args...)
	cmd.Dir = appDir
	output, err := cmd.CombinedOutput()
	message := strings.TrimSpace(string(output))
	if err != nil {
		return fmt.Errorf("appcenter-cli install-local failed: %w: %s", err, message)
	}
	// Some fnOS versions report a failed installation but exit successfully.
	for line := range strings.SplitSeq(message, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		line = strings.TrimSpace(strings.TrimPrefix(line, "[error]"))
		if strings.HasPrefix(line, "install failed") {
			return fmt.Errorf("appcenter-cli install-local failed: %s", message)
		}
	}
	slog.Debug("appcenter-cli install-local 输出", "output", message)
	return nil
}

func (i *Installer) resolveInstallVolume(appName string, labels map[string]string) string {
	if volume := installVolumeFromLabels(labels); volume != "" {
		slog.Info("使用标签指定的安装存储卷", "app", appName, "label", installVolumeLabel, "volume", volume)
		return volume
	}

	if volume := i.defaultInstallVolume(); volume != "" {
		slog.Info("使用 appcenter-cli 的默认安装存储卷", "app", appName, "volume", volume)
		return volume
	}

	slog.Info("未配置安装存储卷，使用默认存储卷", "app", appName, "volume", fallbackInstallVolume)
	return fallbackInstallVolume
}

// manifestAppName reads the appname of the package in appDir, for logging.
func manifestAppName(appDir string) string {
	data, err := os.ReadFile(filepath.Join(appDir, "manifest"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "appname="); ok {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

func installVolumeFromLabels(labels map[string]string) string {
	if labels == nil {
		return ""
	}

	return parseInstallVolume(labels[installVolumeLabel])
}

func (i *Installer) defaultInstallVolume() string {
	cmd := exec.Command(i.appcenterCLIPath, "default-volume")
	output, err := cmd.CombinedOutput()
	if err != nil {
		slog.Debug("查询默认安装存储卷失败", "error", err, "output", strings.TrimSpace(string(output)))
		return ""
	}

	return parseInstallVolume(string(output))
}

func parseInstallVolume(output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ""
	}

	volumeIndex, err := strconv.Atoi(trimmed)
	if err != nil || volumeIndex <= 0 {
		return ""
	}

	return strconv.Itoa(volumeIndex)
}

// Uninstall uninstalls an application
func (i *Installer) Uninstall(appName string) error {
	slog.Info("正在卸载 fnOS 应用", "app", appName)

	// First stop the app
	stopCmd := exec.Command(i.appcenterCLIPath, "stop", appName)
	stopErr := stopCmd.Run()

	// Try to uninstall with appName as argument
	uninstallCmd := exec.Command(i.appcenterCLIPath, "uninstall", appName)
	output, err := uninstallCmd.CombinedOutput()
	if err != nil {
		failure := fmt.Errorf("appcenter-cli uninstall %s failed: %w: %s", appName, err, strings.TrimSpace(string(output)))
		return i.restoreStoppedApp(appName, stopErr, failure)
	}
	installed, err := i.checkAppInstalled(appName)
	if err != nil {
		return i.restoreStoppedApp(appName, stopErr, fmt.Errorf("could not verify uninstall of %s: %w", appName, err))
	}
	if installed {
		return i.restoreStoppedApp(appName, stopErr, fmt.Errorf("appcenter-cli reported success but %s is still installed", appName))
	}

	slog.Info("fnOS 应用卸载成功", "app", appName)
	return nil
}

func (i *Installer) restoreStoppedApp(appName string, stopErr, uninstallErr error) error {
	if stopErr != nil {
		return uninstallErr
	}
	output, err := exec.Command(i.appcenterCLIPath, "start", appName).CombinedOutput()
	if err != nil {
		return &RestoreStoppedAppError{
			UninstallErr: uninstallErr,
			RestoreErr:   fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output))),
		}
	}
	slog.Warn("卸载失败，已恢复应用", "app", appName)
	return uninstallErr
}

// StartApp starts an installed application
func (i *Installer) StartApp(appName string) error {
	if i.IsAppStarting(appName) {
		slog.Info("fnOS 应用正在启动，跳过", "app", appName)
		return nil
	}

	slog.Info("正在启动 fnOS 应用", "app", appName)

	output, err := exec.Command(i.appcenterCLIPath, "start", appName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("appcenter-cli start failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// StopApp stops an installed application
func (i *Installer) StopApp(appName string) error {
	slog.Info("正在停止 fnOS 应用", "app", appName)

	output, err := exec.Command(i.appcenterCLIPath, "stop", appName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("appcenter-cli stop failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// IsAppStarting checks if appcenter already has the app in the transient
// starting state. Starting again in that state can fail with appcenter code 10500.
func (i *Installer) IsAppStarting(appName string) bool {
	cmd := exec.Command(i.appcenterCLIPath, "status", appName)
	output, err := cmd.CombinedOutput()
	if err != nil {
		slog.Debug("检查应用状态失败", "app", appName, "error", err, "output", strings.TrimSpace(string(output)))
		return false
	}

	return parseAppcenterStatus(string(output)) == "starting"
}

// IsAppInstalled checks if an app is installed by parsing appcenter-cli list output
func (i *Installer) IsAppInstalled(appName string) bool {
	installed, err := i.checkAppInstalled(appName)
	if err != nil {
		slog.Debug("获取应用列表失败", "error", err)
		return false
	}
	return installed
}

func (i *Installer) checkAppInstalled(appName string) (bool, error) {
	cmd := exec.Command(i.appcenterCLIPath, "list")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("appcenter-cli list failed: %w: %s", err, strings.TrimSpace(string(output)))
	}

	// Parse table output - look for appName in the first column
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		// Skip header and separator lines
		if strings.HasPrefix(line, "│") {
			// Extract first column (app name)
			parts := strings.Split(line, "│")
			if len(parts) >= 2 {
				installedApp := strings.TrimSpace(parts[1])
				if installedApp == appName {
					slog.Debug("应用已安装", "app", appName)
					return true, nil
				}
			}
		}
	}

	return false, nil
}

func parseAppcenterStatus(output string) string {
	return strings.ToLower(strings.TrimSpace(output))
}
