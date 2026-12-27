package main

import (
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

//go:embed ui/index.html
var uiFS embed.FS

func main() {
	uiAddr := flag.String("ui", "127.0.0.1:18620", "Local Web UI listen address")
	noGUI := flag.Bool("nogui", false, "Do not auto-open desktop window")
	autoConnect := flag.Bool("autoconnect", false, "Automatically connect on startup if logged in")
	cfgFile := flag.String("config", "", "Path to config.json")
	loginUser := flag.String("login-user", "", "Optional CLI login username (for headless Linux setup)")
	loginPass := flag.String("login-pass", "", "Optional CLI login password")
	regMode := flag.Bool("register", false, "Register instead of login when using --login-user")
	devName := flag.String("device-name", "", "Optional custom device name")
	serviceCmd := flag.String("service", "", "Windows service action: install | uninstall | start | stop | status")
	flag.Parse()

	ensureServiceWorkingDir()

	cfgPath := *cfgFile
	if cfgPath == "" {
		cfgPath = defaultConfigPathOnPlatform()
	}

	if *serviceCmd != "" {
		if err := handleServiceCommand(*serviceCmd, *uiAddr, cfgPath); err != nil {
			log.Fatalf("服务操作失败: %v", err)
		}
		return
	}

	inService := isRunningAsService()
	if !inService {
		fmt.Println("================================================================")
		fmt.Printf("  DirectMesh 纯直连虚拟组网 (%s/%s)\n", runtime.GOOS, runtime.GOARCH)
		fmt.Println("  本软件完全免费 可以自由复制传播，版权归原作者所有")
		fmt.Println("  联系邮箱：wpsxy800@gmail.com")
		fmt.Println("================================================================")
	}

	engine, err := NewEngine(cfgPath)
	if err != nil {
		log.Fatalf("初始化 DirectMesh 失败: %v", err)
	}

	// Headless CLI login/register helper (useful for Linux servers)
	if *loginUser != "" && *loginPass != "" {
		action := "login"
		if *regMode {
			action = "register"
		}
		if err := engine.Auth(action, "", *loginUser, *loginPass, *devName); err != nil {
			log.Fatalf("CLI 认证失败: %v", err)
		}
		fmt.Printf("绑定成功！本机虚拟 IP：%s（配置已保存至 %s）\n", engine.cfg.VirtualIP, cfgPath)
		if !*autoConnect {
			return
		}
	}

	if !inService && *autoConnect && engine.cfg.Token != "" {
		if err := engine.Connect(); err != nil {
			engine.AddLog("ERROR", "自动连接失败: "+err.Error())
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, _ := uiFS.ReadFile("ui/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/local/status", func(w http.ResponseWriter, r *http.Request) {
		writeLocalJSON(w, 200, engine.Status())
	})

	mux.HandleFunc("/local/auth", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeLocalJSON(w, 405, map[string]string{"error": "method not allowed"})
			return
		}
		var req struct {
			Action     string `json:"action"` // login | register
			ServerURL  string `json:"server_url"`
			Username   string `json:"username"`
			Password   string `json:"password"`
			DeviceName string `json:"device_name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeLocalJSON(w, 400, map[string]string{"error": "请求格式错误"})
			return
		}
		if err := engine.Auth(req.Action, req.ServerURL, req.Username, req.Password, req.DeviceName); err != nil {
			writeLocalJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeLocalJSON(w, 200, engine.Status())
	})

	mux.HandleFunc("/local/logout", func(w http.ResponseWriter, r *http.Request) {
		engine.Logout()
		writeLocalJSON(w, 200, engine.Status())
	})

	mux.HandleFunc("/local/connect", func(w http.ResponseWriter, r *http.Request) {
		if err := engine.Connect(); err != nil {
			writeLocalJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeLocalJSON(w, 200, engine.Status())
	})

	mux.HandleFunc("/local/disconnect", func(w http.ResponseWriter, r *http.Request) {
		engine.Disconnect()
		writeLocalJSON(w, 200, engine.Status())
	})

	mux.HandleFunc("/local/retry", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			DeviceID string `json:"device_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := engine.RetryPeer(req.DeviceID); err != nil {
			writeLocalJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeLocalJSON(w, 200, map[string]bool{"ok": true})
	})

	mux.HandleFunc("/local/ping", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IP string `json:"ip"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if net.ParseIP(req.IP) == nil {
			writeLocalJSON(w, 400, map[string]string{"error": "无效 IP"})
			return
		}
		out, err := runPingCommand(req.IP)
		writeLocalJSON(w, 200, map[string]any{
			"ok":     err == nil,
			"output": string(out),
		})
	})

	mux.HandleFunc("/local/split", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeLocalJSON(w, 405, map[string]string{"error": "method not allowed"})
			return
		}
		var req struct {
			SplitMode string         `json:"split_mode"`
			SplitApps []SplitAppRule `json:"split_apps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeLocalJSON(w, 400, map[string]string{"error": "请求格式错误"})
			return
		}
		if err := engine.SetSplitTunnel(req.SplitMode, req.SplitApps); err != nil {
			writeLocalJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeLocalJSON(w, 200, engine.Status())
	})

	mux.HandleFunc("/local/processes", func(w http.ResponseWriter, r *http.Request) {
		writeLocalJSON(w, 200, map[string]any{
			"apps": ListRunningApps(),
		})
	})

	ln, err := net.Listen("tcp", *uiAddr)
	if err != nil {
		log.Fatalf("监听本地 UI 端口 %s 失败: %v", *uiAddr, err)
	}
	uiURL := "http://" + ln.Addr().String()
	srv := &http.Server{Handler: mux}

	if inService {
		if err := runAsWindowsService(engine, srv, func() error { return srv.Serve(ln) }); err != nil {
			log.Fatalf("Windows 服务运行异常: %v", err)
		}
		return
	}

	fmt.Printf("DirectMesh 本地控制界面已启动: %s\n", uiURL)

	if !*noGUI {
		go func() {
			time.Sleep(300 * time.Millisecond)
			openAppWindow(uiURL)
		}()
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		engine.Disconnect()
		_ = srv.Close()
	}()

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("UI 服务异常: %v", err)
	}
}

func writeLocalJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
