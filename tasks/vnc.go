//go:build windows

package tasks

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const serviceName = "uvnc_service"

type VNCService struct {
	mu         sync.Mutex
	opMu       sync.Mutex // 串行化服务安装/启停/重启，避免状态循环与轮换并发操作 SCM
	isRunning  bool
	hasConn    bool
	serverPath string
	viewerPath string
	configPath string
	port       int
}

func newVNCService(baseDir string) *VNCService {
	s := &VNCService{
		serverPath: filepath.Join(baseDir, "winvnc.exe"),
		viewerPath: filepath.Join(baseDir, "vncviewer.exe"),
		configPath: filepath.Join(baseDir, "ultravnc.ini"),
		port:       5900, // 默认端口，后续从配置读取
	}
	if p := s.readPortFromConfig(); p > 0 {
		s.port = p
	}
	return s
}

// GetPort 返回 VNC 实际监听端口
func (s *VNCService) GetPort() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
}

// readPortFromConfig 从 ultravnc.ini [admin] 段读取 PortNumber
func (s *VNCService) readPortFromConfig() int {
	data, err := os.ReadFile(s.configPath)
	if err != nil {
		return 0
	}
	inAdmin := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if lower == "[admin]" {
			inAdmin = true
			continue
		}
		if strings.HasPrefix(lower, "[") && strings.HasSuffix(lower, "]") {
			inAdmin = false
			continue
		}
		if inAdmin && strings.HasPrefix(lower, "portnumber=") {
			val := strings.TrimSpace(trimmed[len("portnumber="):])
			var port int
			fmt.Sscanf(val, "%d", &port)
			if port > 0 {
				return port
			}
		}
	}
	return 0
}

// openSCM 以完整权限打开服务控制管理器
func openSCM() (windows.Handle, error) {
	return windows.OpenSCManager(nil, nil, windows.SC_MANAGER_ALL_ACCESS)
}

// openServiceRaw 以指定权限打开服务，返回原始 Handle
func openServiceRaw(scm windows.Handle, name string, access uint32) (windows.Handle, error) {
	return windows.OpenService(scm, windows.StringToUTF16Ptr(name), access)
}

// svcFromHandle 将原始 Handle 包装为 *mgr.Service 以使用 Query/Control 方法
func svcFromHandle(h windows.Handle) *mgr.Service {
	return &mgr.Service{Handle: h}
}

// EnsureService 确保 uvnc_service 已安装并运行；不存在则安装，未运行则启动
func (s *VNCService) EnsureService() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	return s.ensureServiceLocked()
}

// Restart 重启 VNC 服务，使新写入 ultravnc.ini 的配置生效。
// winvnc 只在启动时读取一次 ini，运行中改文件不会被重载，必须重启服务进程。
func (s *VNCService) Restart() error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.stopLocked()
	return s.ensureServiceLocked()
}

func (s *VNCService) ensureServiceLocked() error {
	if _, err := os.Stat(s.serverPath); os.IsNotExist(err) {
		return fmt.Errorf("winvnc.exe 不存在: %s", s.serverPath)
	}

	scm, err := openSCM()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败: %w", err)
	}
	defer windows.CloseServiceHandle(scm)

	// 尝试打开服务（SERVICE_START 用于启动，SERVICE_QUERY_STATUS 用于查询状态）
	svcH, err := openServiceRaw(scm, serviceName,
		windows.SERVICE_START|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		// 服务不存在，安装并启动
		return s.installAndStartService(scm)
	}
	defer windows.CloseServiceHandle(svcH)

	// 服务存在，检查运行状态
	status, err := svcFromHandle(svcH).Query()
	if err != nil {
		return fmt.Errorf("查询服务状态失败: %w", err)
	}

	if status.State == svc.Running {
		s.mu.Lock()
		s.isRunning = true
		s.mu.Unlock()
		return nil
	}

	// 服务未运行，尝试启动
	if err := svcFromHandle(svcH).Start(); err != nil {
		// 启动失败，删除后重新安装
		windows.CloseServiceHandle(svcH)
		delH, delErr := openServiceRaw(scm, serviceName, windows.DELETE)
		if delErr == nil {
			windows.DeleteService(delH)
			windows.CloseServiceHandle(delH)
			time.Sleep(2 * time.Second)
		}
		return s.installAndStartService(scm)
	}

	time.Sleep(2 * time.Second)
	s.mu.Lock()
	s.isRunning = true
	s.mu.Unlock()
	return nil
}

func (s *VNCService) installAndStartService(scm windows.Handle) error {
	// 确保 ultravnc.portable 存在，让 winvnc 从 exe 同目录读取 ini
	portablePath := filepath.Join(filepath.Dir(s.serverPath), "ultravnc.portable")
	if _, err := os.Stat(portablePath); os.IsNotExist(err) {
		os.WriteFile(portablePath, []byte{}, 0644)
	}

	// 通过 SCM 安装服务，可执行路径为 winvnc.exe -service
	svcPath := `"` + s.serverPath + `" -service`

	svcH, err := windows.CreateService(scm,
		windows.StringToUTF16Ptr(serviceName),       // lpServiceName
		windows.StringToUTF16Ptr("UltraVNC Server"), // lpDisplayName
		windows.SERVICE_ALL_ACCESS,                   // dwDesiredAccess
		windows.SERVICE_WIN32_OWN_PROCESS,            // dwServiceType
		windows.SERVICE_AUTO_START,                   // dwStartType（自动启动）
		windows.SERVICE_ERROR_NORMAL,                 // dwErrorControl
		windows.StringToUTF16Ptr(svcPath),            // lpBinaryPathName
		nil,                                          // lpLoadOrderGroup
		nil,                                          // lpdwTagId
		nil,                                          // lpDependencies
		windows.StringToUTF16Ptr("LocalSystem"),      // lpServiceStartName
		nil,                                          // lpPassword
	)
	if err != nil {
		return fmt.Errorf("安装服务失败: %w", err)
	}
	defer windows.CloseServiceHandle(svcH)

	// 设置延迟自动启动（Automatic Delayed Start）
	// SERVICE_CONFIG_DELAYED_AUTO_START_INFO = 3
	type delayedAutoStartInfo struct {
		fDelayedAutostart int32
	}
	info := delayedAutoStartInfo{fDelayedAutostart: 1}
	windows.ChangeServiceConfig2(svcH, 3, (*byte)(unsafe.Pointer(&info)))

	// 设置 SoftwareSASGeneration 允许服务发送 SAS（Ctrl+Alt+Del）
	key, _, err := registry.CreateKey(
		registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`,
		registry.SET_VALUE)
	if err == nil {
		key.SetDWordValue("SoftwareSASGeneration", 1)
		key.Close()
	}

	// 直接用创建好的句柄启动（已有 SERVICE_ALL_ACCESS）
	if err := svcFromHandle(svcH).Start(); err != nil {
		return fmt.Errorf("启动服务失败: %w", err)
	}

	time.Sleep(2 * time.Second)
	s.mu.Lock()
	s.isRunning = true
	s.mu.Unlock()
	return nil
}

// SetPassword 将 ID 作为 VNC 密码，用官方算法实时加密后写入配置。
// 注意：winvnc 只在启动时读取一次 ini，写入后需 Restart 重启服务才生效。
func (s *VNCService) SetPassword(id string) error {
	encrypted := vncEncryptPassword(id)

	// 只替换 passwd= 和 passwd2= 等号后面的值，不覆盖其他配置
	return s.replacePassword(s.configPath, encrypted)
}

// replacePassword 只替换 ini 文件中 passwd= 和 passwd2= 的值，其他内容不动。
// 文件不存在时创建最小配置；配置里没有 passwd 行时补进 [UltraVNC] 段；
// 写入失败返回错误——密码写不进去不能静默通过（否则 ID 轮换成了空转）。
func (s *VNCService) replacePassword(configPath, encrypted string) error {
	data, err := os.ReadFile(configPath)
	var lines []string
	switch {
	case err == nil:
		lines = strings.Split(string(data), "\n")
	case os.IsNotExist(err):
		lines = []string{"[UltraVNC]", "", "[admin]", "UseRegistry=0", "DisableTrayIcon=0", ""}
	default:
		return err
	}

	replaced := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "passwd=") && !strings.HasPrefix(lower, "passwd2=") {
			lines[i] = "passwd=" + encrypted
			replaced = true
		} else if strings.HasPrefix(lower, "passwd2=") {
			lines[i] = "passwd2=" + encrypted
			replaced = true
		}
	}
	if !replaced {
		pwdLines := []string{"passwd=" + encrypted, "passwd2=" + encrypted}
		idx := -1
		for i, line := range lines {
			if strings.TrimSpace(strings.ToLower(line)) == "[ultravnc]" {
				idx = i
				break
			}
		}
		if idx >= 0 {
			lines = append(lines[:idx+1], append(pwdLines, lines[idx+1:]...)...)
		} else {
			lines = append(lines, "[UltraVNC]")
			lines = append(lines, pwdLines...)
		}
	}
	return os.WriteFile(configPath, []byte(strings.Join(lines, "\n")), 0644)
}

func (s *VNCService) writeConfig(configPath, ultravncSection string) {
	existing := ""
	if data, err := os.ReadFile(configPath); err == nil {
		existing = string(data)
	}

	if existing == "" {
		content := ultravncSection + "\n[admin]\nUseRegistry=0\nDisableTrayIcon=0\n"
		os.WriteFile(configPath, []byte(content), 0644)
		return
	}

	updated := replaceSection(existing, "[ultravnc]", ultravncSection)
	os.WriteFile(configPath, []byte(updated), 0644)
}

// Stop 停止 VNC 服务，并等待其完全停止
func (s *VNCService) Stop() {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.stopLocked()
}

func (s *VNCService) stopLocked() {
	scm, err := openSCM()
	if err != nil {
		return
	}
	defer windows.CloseServiceHandle(scm)

	svcH, err := openServiceRaw(scm, serviceName,
		windows.SERVICE_STOP|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return
	}
	defer windows.CloseServiceHandle(svcH)

	status, err := svcFromHandle(svcH).Query()
	if err != nil {
		return
	}

	if status.State == svc.Running {
		svcFromHandle(svcH).Control(svc.Stop)
	}
	// 等待服务真正停下来，重启时立即 Start 才不会因 STOP_PENDING 失败
	waitForState(svcFromHandle(svcH), svc.Stopped, 10*time.Second)

	s.mu.Lock()
	s.isRunning = false
	s.mu.Unlock()
}

// waitForState 轮询等待服务进入目标状态，超时返回 false
func waitForState(svcH *mgr.Service, want svc.State, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		status, err := svcH.Query()
		if err != nil {
			return false
		}
		if status.State == want {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (s *VNCService) isServiceRunning() bool {
	scm, err := openSCM()
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(scm)

	svcH, err := openServiceRaw(scm, serviceName, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(svcH)

	status, err := svcFromHandle(svcH).Query()
	if err != nil {
		return false
	}

	return status.State == svc.Running
}

func (s *VNCService) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.isServiceRunning()
	s.isRunning = running
	return running
}

func (s *VNCService) RefreshConnectionState() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isServiceRunning() {
		s.isRunning = false
		s.hasConn = false
		return
	}
	s.isRunning = true
	s.hasConn = hasEstablishedConnections(s.port)
}

func (s *VNCService) HasActiveConnection() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasConn
}

func (s *VNCService) LaunchViewer(ip string, port int, password string) error {
	addr := fmt.Sprintf("%s:%d", ip, port)
	args := []string{
		addr,
		"/password", password,
		"/encoding", "ultra2",
		"/notoolbar",
		// "/nohotkeys",
		// "/scale", "2/3",
	}
	return exec.Command(s.viewerPath, args...).Start()
}

// hasEstablishedConnections 通过 netstat 检测是否有已建立的 TCP 连接到指定端口
func hasEstablishedConnections(port int) bool {
	cmd := exec.Command("netstat", "-an")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return false
	}

	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		if !strings.Contains(line, "ESTABLISHED") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		localAddr := parts[1]
		if idx := strings.LastIndex(localAddr, ":"); idx != -1 {
			localPort := localAddr[idx+1:]
			if localPort == fmt.Sprintf("%d", port) {
				return true
			}
		}
	}
	return false
}

// replaceSection 替换 ini 文件中指定段的内容（大小写不敏感）
func replaceSection(content, section, newSection string) string {
	lines := splitLines(content)
	sectionLower := strings.ToLower(section)

	start := -1
	for i, line := range lines {
		if strings.TrimSpace(strings.ToLower(line)) == sectionLower {
			start = i
			break
		}
	}

	if start == -1 {
		return content + "\n" + newSection
	}

	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			end = i
			break
		}
	}

	result := strings.Join(lines[:start], "") + newSection + strings.Join(lines[end:], "")
	return result
}

func splitLines(s string) []string {
	var lines []string
	for len(s) > 0 {
		idx := strings.Index(s, "\n")
		if idx == -1 {
			lines = append(lines, s)
			break
		}
		lines = append(lines, s[:idx+1])
		s = s[idx+1:]
	}
	return lines
}
