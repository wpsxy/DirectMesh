//go:build !windows

package main

import "strings"

type SplitAppRule struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type RunningAppInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type SplitTunnelController struct {
	mode string
	apps []SplitAppRule
}

func NewSplitTunnelController() *SplitTunnelController {
	return &SplitTunnelController{mode: "all"}
}

func NormalizeSplitMode(m string) string {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "whitelist", "blacklist":
		return strings.ToLower(strings.TrimSpace(m))
	default:
		return "all"
	}
}

func (c *SplitTunnelController) Configure(mode string, apps []SplitAppRule, virtualIP string) {
	c.mode = NormalizeSplitMode(mode)
	c.apps = append([]SplitAppRule(nil), apps...)
}

func (c *SplitTunnelController) GetConfig() (string, []SplitAppRule) {
	return c.mode, append([]SplitAppRule(nil), c.apps...)
}

func (c *SplitTunnelController) AllowOutboundPacket(pkt []byte) (bool, string) {
	return true, ""
}

func (c *SplitTunnelController) ShouldLogDrop(app string) bool {
	return false
}

func CleanupSplitFirewallRules() {}

func ListRunningApps() []RunningAppInfo {
	return nil
}
