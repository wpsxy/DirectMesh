//go:build !windows

package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
)

func isRunningAsService() bool {
	return false
}

func ensureServiceWorkingDir() {}

func defaultConfigPathOnPlatform() string {
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		return "/etc/directmesh/config.json"
	}
	appData, err := os.UserConfigDir()
	if err != nil {
		appData = "."
	}
	return filepath.Join(appData, "DirectMesh", "config.json")
}

func runAsWindowsService(engine *Engine, srv *http.Server, serveFn func() error) error {
	return errors.New("windows service mode is only supported on Windows")
}

func handleServiceCommand(cmd string, uiAddr string, cfgPath string) error {
	return errors.New("--service 命令仅支持 Windows，Linux 请使用 systemctl 管理 directmesh.service")
}
