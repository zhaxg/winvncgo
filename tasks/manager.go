package tasks

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// rotationInterval 密码使用超过该时长后，空闲时自动轮换
	rotationInterval = 30 * time.Minute
	// rotationCheckInterval 轮换条件的检查间隔
	rotationCheckInterval = 30 * time.Second
)

type Manager struct {
	config    Config
	vnc       *VNCService
	rdb       *RedisClient
	localIP   string
	currentID string
	logFile   string
	done      chan struct{}

	mu           sync.Mutex // 保护 currentID/pwdChangedAt，串行化 RefreshID
	pwdChangedAt time.Time  // 当前密码写入 ini 的时刻（轮换计时起点）
}

func newManager(cfg Config, baseDir string) *Manager {
	return &Manager{
		config:  cfg,
		vnc:     newVNCService(baseDir),
		logFile: filepath.Join(baseDir, "winvncgo.log"),
		done:    make(chan struct{}),
	}
}

func (m *Manager) Initialize() {
	cc := m.config.ControlCenter()
	if cc.Enabled {
		m.rdb = redisNew(
			cc.Host, cc.Port,
			cc.Password, cc.User,
			cc.KeyPrefix, cc.TTL,
		)
	}
	m.localIP = getLocalIP()
	warnIfNotElevated(m)

	// 确保 VNC 服务已安装并运行
	if err := m.vnc.EnsureService(); err != nil {
		m.log(fmt.Sprintf("VNC 服务启动失败: %v", err))
	}

	m.RefreshID()
	m.log("应用启动成功")
}

// rotationDue 判断自动轮换条件：密码已使用超过 rotationInterval 且当前无活跃连接。
// 有连接时不轮换，密码超龄后等到空闲的下一次检查再轮换。
func rotationDue(pwdAge time.Duration, hasActiveConn bool) bool {
	return pwdAge >= rotationInterval && !hasActiveConn
}

// rotationLoop 定时检查轮换条件：密码使用超过半小时且当前空闲时轮换 ID。
// 轮换会改写 ultravnc.ini 并重启 VNC 服务，新密码立即生效
// （winvnc 只在启动时读一次 ini，不重启不生效）。
func (m *Manager) rotationLoop() {
	ticker := time.NewTicker(rotationCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.mu.Lock()
			age := time.Since(m.pwdChangedAt)
			m.mu.Unlock()
			m.vnc.RefreshConnectionState()
			if !rotationDue(age, m.vnc.HasActiveConnection()) {
				continue
			}
			if err := m.RefreshID(); err != nil {
				m.log(fmt.Sprintf("定时轮换跳过: %v", err))
			} else {
				m.log("定时轮换 ID 完成")
			}
		case <-m.done:
			return
		}
	}
}

func (m *Manager) currentStatus() StatusEvent {
	m.mu.Lock()
	id := m.currentID
	m.mu.Unlock()
	vncStatus := "已停止"
	if m.vnc.IsRunning() {
		vncStatus = "运行中"
	}
	redisStatus := "未连接"
	if m.rdb != nil && m.rdb.IsConnected() {
		redisStatus = "已连接"
	}
	connStatus := "未运行"
	if m.vnc.HasActiveConnection() {
		connStatus = "有活跃连接"
	} else if m.vnc.IsRunning() {
		connStatus = "等待连接"
	}
	return StatusEvent{IP: m.localIP, ID: id, VNC: vncStatus, Redis: redisStatus, Conn: connStatus}
}

func (m *Manager) GetStatus() map[string]interface{} {
	s := m.currentStatus()
	return map[string]interface{}{
		"localIP":             s.IP,
		"currentId":           s.ID,
		"vnc":                 s.VNC,
		"redis":               s.Redis,
		"connection":          s.Conn,
		"hasActiveConnection": m.vnc.HasActiveConnection(),
	}
}

// RefreshID 轮换设备 ID：生成新 ID 写入 ultravnc.ini，重启 VNC 服务使新密码立即生效。
// 有活跃连接时不允许轮换。
func (m *Manager) RefreshID() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.vnc.RefreshConnectionState()
	if m.vnc.HasActiveConnection() {
		m.log("当前有活跃连接，跳过 ID 轮换")
		return fmt.Errorf("当前有活跃连接")
	}
	if m.currentID != "" && m.rdb != nil && m.rdb.IsConnected() {
		m.rdb.Del(m.currentID)
	}

	// 生成唯一 ID（最多重试 10 次）
	var newID string
	var err error
	for i := 0; i < 10; i++ {
		newID, err = generateID()
		if err != nil {
			return err
		}
		// 尝试用 SETNX 注册到 Redis
		// 如果 Redis 不可用，SetNX 返回 true，允许继续
		// 如果 Redis 可用但 ID 已存在，SetNX 返回 false，重新生成
		if m.rdb != nil {
			ttl := time.Duration(m.config.ControlCenter().TTL) * time.Minute
			if m.rdb.SetNX(newID, fmt.Sprintf("%s:%d", m.localIP, m.vnc.GetPort()), ttl) {
				break
			}
			m.log(fmt.Sprintf("ID %s 已被占用，重新生成", newID))
		} else {
			// Redis 不可用，直接使用
			break
		}
	}
	m.log(fmt.Sprintf("ID 已生成: %s", newID))

	if err := m.vnc.SetPassword(newID); err != nil {
		m.log(fmt.Sprintf("配置写入失败: %v", err))
		return err
	}
	m.currentID = newID
	m.pwdChangedAt = time.Now()
	m.log("密码已更新")

	// winvnc 只在启动时读一次 ini，必须重启服务新密码才生效
	if err := m.vnc.Restart(); err != nil {
		m.log(fmt.Sprintf("VNC 服务重启失败: %v", err))
		return err
	}
	m.log("VNC 服务已重启，新密码生效")

	// 如果 Redis 可用且未注册，尝试普通 SET（兼容旧逻辑）
	if m.rdb != nil && m.rdb.IsConnected() {
		port := m.vnc.GetPort()
		if m.rdb.Set(newID, fmt.Sprintf("%s:%d", m.localIP, port)) {
			m.log(fmt.Sprintf("已注册到控制中心 (%s:%d)", m.localIP, port))
		} else {
			m.log("控制中心注册失败")
		}
	}
	return nil
}

func (m *Manager) Connect(remoteID, remoteIP string) error {
	if remoteID == "" {
		return fmt.Errorf("请输入远程 ID")
	}
	targetIP := remoteIP
	targetPort := m.vnc.GetPort()

	if targetIP == "" && m.rdb != nil && m.rdb.IsConnected() {
		m.log("正在查询对方 IP...")
		result, ok := m.rdb.Get(remoteID)
		if ok && result != "" {
			for i := len(result) - 1; i >= 0; i-- {
				if result[i] == ':' {
					targetIP = result[:i]
					fmt.Sscanf(result[i+1:], "%d", &targetPort)
					break
				}
			}
			m.log(fmt.Sprintf("查询成功: %s:%d", targetIP, targetPort))
		} else {
			return fmt.Errorf("未找到该 ID，请手动输入 IP")
		}
	} else if targetIP == "" {
		return fmt.Errorf("控制中心不可用，请输入对方 IP")
	}

	// 手动输入支持 IP:Port 格式，如 192.168.1.100:5901
	if idx := strings.LastIndex(targetIP, ":"); idx != -1 {
		port := 0
		fmt.Sscanf(targetIP[idx+1:], "%d", &port)
		if port > 0 {
			targetIP = targetIP[:idx]
			targetPort = port
		}
	}

	m.log(fmt.Sprintf("正在连接 %s:%d...", targetIP, targetPort))
	return m.vnc.LaunchViewer(targetIP, targetPort, remoteID)
}

func (m *Manager) CopyID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentID
}

func (m *Manager) Shutdown() {
	close(m.done)

	// 安全关闭：删除 Redis 注册信息，防止程序关闭后被连接
	if m.currentID != "" && m.rdb != nil && m.rdb.IsConnected() {
		m.rdb.Del(m.currentID)
		m.log("已从控制中心注销")
	}

	// 写入随机密码：winvnc 不重载 ini，该密码在下次服务启动时生效
	randomPwd, err := generateID()
	if err != nil {
		m.log("生成随机密码失败")
	} else {
		if err := m.vnc.SetPassword(randomPwd); err != nil {
			m.log("设置随机密码失败")
		} else {
			m.log("已写入随机密码")
		}
	}

	// 停止 VNC 服务：运行中的服务仍持有旧密码，只有停下才真正断开与防连
	m.vnc.Stop()
	m.log("VNC 服务已停止")

	if m.rdb != nil {
		m.rdb.Close()
	}
}

func (m *Manager) log(msg string) {
	// 统一走应用日志（winvncgo.log），启动阶段即可记录
	appLog(msg)
}
