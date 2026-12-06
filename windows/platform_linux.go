//go:build linux

package main

import (
	"os/exec"
)

func openAppWindow(url string) {
	_ = exec.Command("xdg-open", url).Start()
}

func runPingCommand(ip string) ([]byte, error) {
	return exec.Command("ping", "-c", "2", "-W", "2", ip).CombinedOutput()
}
