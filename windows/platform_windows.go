//go:build windows

package main

import (
	"os"
	"os/exec"
)

func openAppWindow(url string) {
	edgePaths := []string{
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
	}
	for _, p := range edgePaths {
		if _, err := os.Stat(p); err == nil {
			_ = exec.Command(p, "--app="+url, "--window-size=1080,760").Start()
			return
		}
	}
	_ = exec.Command("cmd", "/c", "start", "", url).Start()
}

func runPingCommand(ip string) ([]byte, error) {
	return exec.Command("ping", "-n", "2", "-w", "1500", ip).CombinedOutput()
}
