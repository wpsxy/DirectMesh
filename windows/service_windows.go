//go:build windows

package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	WinServiceName        = "DirectMeshService"
	WinServiceDisplayName = "DirectMesh Pure-Direct Mesh VPN"
	WinServiceDesc        = "DirectMesh 纯直连点对点虚拟组网核心服务（开机未登录系统自动完成组网，零中继）"
)

func isRunningAsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// defaultConfigPathOnPlatform returns C:\ProgramData\DirectMesh\config.json on Windows,
// automatically migrating an existing %APPDATA%\DirectMesh\config.json if present so
// upgraded users keep their account, device_id, and fixed 10.1.16.x virtual IP.
func defaultConfigPathOnPlatform() string {
	progData := strings.TrimSpace(os.Getenv("ProgramData"))
	if progData == "" {
		progData = `C:\ProgramData`
	}
	sysPath := filepath.Join(progData, "DirectMesh", "config.json")
	if _, err := os.Stat(sysPath); err == nil {
		return sysPath
	}

	// Best-effort migrate legacy %APPDATA%\DirectMesh\config.json
	if appData, err := os.UserConfigDir(); err == nil && appData != "" {
		legacy := filepath.Join(appData, "DirectMesh", "config.json")
		if raw, err := os.ReadFile(legacy); err == nil && len(raw) > 10 {
			_ = os.MkdirAll(filepath.Dir(sysPath), 0750)
			if err := os.WriteFile(sysPath, raw, 0600); err == nil {
				return sysPath
			}
		}
	}
	return sysPath
}

// ensureServiceWorkingDir ensures wintun.dll next to directmesh-core.exe is found when
// launched by Windows SCM (whose default working directory is C:\Windows\System32).
func ensureServiceWorkingDir() {
	if exe, err := os.Executable(); err == nil {
		_ = os.Chdir(filepath.Dir(exe))
	}
}

type directMeshWinService struct {
	engine *Engine
	srv    *http.Server
	serveFn func() error
}

func (s *directMeshWinService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}

	// Start local management HTTP API
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.serveFn()
	}()

	// Report Running promptly to Windows SCM before network-dependent auto-connect retries
	changes <- svc.Status{State: svc.Running, Accepts: accepts}

	// Background auto-connect loop (handles early boot before NIC/DHCP is fully ready)
	stopRetry := make(chan struct{})
	go func() {
		delays := []time.Duration{1 * time.Second, 3 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second}
		attempt := 0
		for {
			s.engine.mu.RLock()
			hasToken := s.engine.cfg.Token != ""
			running := s.engine.running
			s.engine.mu.RUnlock()

			if running {
				return
			}
			if hasToken {
				if err := s.engine.Connect(); err != nil {
					s.engine.AddLog("WARN", fmt.Sprintf("系统服务自动组网重试(#%d): %v", attempt+1, err))
				} else {
					s.engine.AddLog("INFO", "系统服务已在未登录操作系统状态下自动完成组网")
					return
				}
			} else {
				// Not logged in yet; check periodically until user logs in via GUI or CLI
				select {
				case <-stopRetry:
					return
				case <-time.After(15 * time.Second):
					continue
				}
			}

			wait := delays[len(delays)-1]
			if attempt < len(delays) {
				wait = delays[attempt]
			}
			attempt++
			select {
			case <-stopRetry:
				return
			case <-time.After(wait):
			}
		}
	}()

	for {
		select {
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				log.Printf("[Service] HTTP server stopped unexpectedly: %v", err)
			}
			close(stopRetry)
			changes <- svc.Status{State: svc.StopPending}
			s.engine.Disconnect()
			changes <- svc.Status{State: svc.Stopped}
			return false, 0

		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				close(stopRetry)
				s.engine.AddLog("INFO", "收到系统服务停止信号，正在安全释放虚拟网卡...")
				s.engine.Disconnect()
				_ = s.srv.Close()
				changes <- svc.Status{State: svc.Stopped}
				return false, 0
			}
		}
	}
}

func runAsWindowsService(engine *Engine, srv *http.Server, serveFn func() error) error {
	// Also write service logs to ProgramData\DirectMesh\service.log for troubleshooting
	progData := strings.TrimSpace(os.Getenv("ProgramData"))
	if progData == "" {
		progData = `C:\ProgramData`
	}
	logPath := filepath.Join(progData, "DirectMesh", "service.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0750)
	if lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0640); err == nil {
		defer lf.Close()
		log.SetOutput(io.MultiWriter(lf))
	}

	engine.mu.Lock()
	engine.serviceMode = true
	engine.mu.Unlock()
	engine.AddLog("INFO", "DirectMesh 正在以 Windows 系统服务模式（Session 0 / 未登录可组网）运行")

	return svc.Run(WinServiceName, &directMeshWinService{
		engine:  engine,
		srv:     srv,
		serveFn: serveFn,
	})
}

func handleServiceCommand(cmd string, uiAddr string, cfgPath string) error {
	switch strings.ToLower(strings.TrimSpace(cmd)) {
	case "install":
		return installWinService(uiAddr, cfgPath)
	case "uninstall", "remove":
		return uninstallWinService()
	case "start":
		return startWinService()
	case "stop":
		return stopWinService()
	case "status":
		st, err := queryWinServiceStatus()
		if err != nil {
			return err
		}
		fmt.Println("DirectMeshService:", st)
		return nil
	default:
		return fmt.Errorf("未知服务指令 %q（支持: install | uninstall | start | stop | status）", cmd)
	}
}

func installWinService(uiAddr, cfgPath string) error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	exePath, _ = filepath.Abs(exePath)

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接 Windows 服务管理器失败（请以管理员身份运行）: %w", err)
	}
	defer m.Disconnect()

	if existing, err := m.OpenService(WinServiceName); err == nil {
		_, _ = existing.Control(svc.Stop)
		time.Sleep(800 * time.Millisecond)
		_ = existing.Delete()
		_ = existing.Close()
		time.Sleep(500 * time.Millisecond)
	}

	args := []string{"--nogui", "--autoconnect", "--ui", uiAddr}
	if cfgPath != "" {
		args = append(args, "--config", cfgPath)
	}
	s, err := m.CreateService(WinServiceName, exePath, mgr.Config{
		DisplayName:      WinServiceDisplayName,
		Description:      WinServiceDesc,
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: false,
	}, args...)
	if err != nil {
		return fmt.Errorf("创建 Windows 系统服务失败: %w", err)
	}
	defer s.Close()

	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 86400)

	if err := s.Start(); err != nil {
		return fmt.Errorf("服务已注册但启动失败: %w", err)
	}
	fmt.Printf("Windows 系统服务 %s 已注册并启动（开机未登录系统自动组网）\n", WinServiceName)
	return nil
}

func uninstallWinService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接 Windows 服务管理器失败: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(WinServiceName)
	if err != nil {
		return nil // already absent
	}
	defer s.Close()
	_, _ = s.Control(svc.Stop)
	for i := 0; i < 15; i++ {
		st, err := s.Query()
		if err != nil || st.State == svc.Stopped {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err := s.Delete(); err != nil {
		return fmt.Errorf("卸载服务失败: %w", err)
	}
	fmt.Printf("Windows 系统服务 %s 已停止并移除\n", WinServiceName)
	return nil
}

func startWinService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(WinServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Start()
}

func stopWinService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(WinServiceName)
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = s.Control(svc.Stop)
	return err
}

func queryWinServiceStatus() (string, error) {
	m, err := mgr.Connect()
	if err != nil {
		return "", err
	}
	defer m.Disconnect()
	s, err := m.OpenService(WinServiceName)
	if err != nil {
		return "NOT_INSTALLED", nil
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return "", err
	}
	switch st.State {
	case svc.Running:
		return "RUNNING", nil
	case svc.Stopped:
		return "STOPPED", nil
	case svc.StartPending:
		return "START_PENDING", nil
	case svc.StopPending:
		return "STOP_PENDING", nil
	default:
		return fmt.Sprintf("STATE_%d", st.State), nil
	}
}
