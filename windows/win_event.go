//go:build windows

package main

import (
	"golang.org/x/sys/windows"
)

func waitForEvent(handle windows.Handle, ms uint32) {
	_, _ = windows.WaitForSingleObject(handle, ms)
}
