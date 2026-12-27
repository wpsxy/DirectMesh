//go:build windows

package main

import (
	"encoding/binary"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modIphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modIphlpapi.NewProc("GetExtendedTcpTable")
	procGetExtendedUdpTable = modIphlpapi.NewProc("GetExtendedUdpTable")
)

const (
	afInet                 = 2
	tcpTableOwnerPidAll    = 5
	udpTableOwnerPid       = 1
	processQueryLimitedInf = 0x1000
	fwRulePrefix           = "DirectMesh-Split-"
)

type SplitAppRule struct {
	Name string `json:"name"` // Display name, e.g. "远程桌面 (mstsc.exe)"
	Path string `json:"path"` // Full .exe path or executable filename (case-insensitive)
}

type RunningAppInfo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type cachedPortOwner struct {
	exePath string
	exeName string
	expires time.Time
}

type SplitTunnelController struct {
	mu          sync.RWMutex
	mode        string // "all" | "whitelist" | "blacklist"
	apps        []SplitAppRule
	exactPaths  map[string]bool
	exactNames  map[string]bool
	cacheMu     sync.RWMutex
	portCache   map[uint64]cachedPortOwner // key: (proto<<16)|srcPort
	pidCache    map[uint32]cachedPortOwner
	lastLogMu   sync.Mutex
	lastLogTime map[string]time.Time
}

func NewSplitTunnelController() *SplitTunnelController {
	return &SplitTunnelController{
		mode:        "all",
		exactPaths:  make(map[string]bool),
		exactNames:  make(map[string]bool),
		portCache:   make(map[uint64]cachedPortOwner),
		pidCache:    make(map[uint32]cachedPortOwner),
		lastLogTime: make(map[string]time.Time),
	}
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
	mode = NormalizeSplitMode(mode)
	clean := make([]SplitAppRule, 0, len(apps))
	paths := make(map[string]bool)
	names := make(map[string]bool)
	seen := make(map[string]bool)

	for _, a := range apps {
		p := strings.TrimSpace(a.Path)
		if p == "" {
			continue
		}
		normP := strings.ToLower(filepath.Clean(p))
		if seen[normP] {
			continue
		}
		seen[normP] = true
		name := strings.TrimSpace(a.Name)
		base := strings.ToLower(filepath.Base(normP))
		if name == "" {
			name = filepath.Base(p)
		}
		clean = append(clean, SplitAppRule{Name: name, Path: p})
		if strings.ContainsAny(p, `\/`) {
			paths[normP] = true
		} else {
			names[base] = true
		}
	}

	c.mu.Lock()
	c.mode = mode
	c.apps = clean
	c.exactPaths = paths
	c.exactNames = names
	c.mu.Unlock()

	// Sync Windows Firewall rules asynchronously so blacklisted apps cannot even bind/use DM subnet
	go c.syncFirewallRules(mode, clean)
}

func (c *SplitTunnelController) GetConfig() (string, []SplitAppRule) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cp := append([]SplitAppRule(nil), c.apps...)
	return c.mode, cp
}

// AllowOutboundPacket checks an outgoing IPv4 packet read from DirectMesh Wintun adapter
// against the configured Per-App Split Tunneling policy.
// Returns (allowed, matchedAppNameOrPath).
func (c *SplitTunnelController) AllowOutboundPacket(pkt []byte) (bool, string) {
	c.mu.RLock()
	mode := c.mode
	if mode == "all" {
		c.mu.RUnlock()
		return true, ""
	}
	paths := c.exactPaths
	names := c.exactNames
	c.mu.RUnlock()

	if len(pkt) < 20 || (pkt[0]>>4) != 4 {
		return true, ""
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl {
		return true, ""
	}
	proto := pkt[9]
	// Always allow ICMP (ping diagnostics) in blacklist/all; in whitelist also allow ICMP unless blocked explicitly
	if proto == 1 {
		return true, "icmp"
	}
	if (proto != 6 && proto != 17) || len(pkt) < ihl+4 {
		return mode != "whitelist", ""
	}

	srcIP := binary.BigEndian.Uint32(pkt[12:16])
	srcPort := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
	exePath, exeName := c.lookupSocketOwner(proto, srcIP, srcPort)

	matched := false
	if exePath != "" {
		normPath := strings.ToLower(filepath.Clean(exePath))
		if paths[normPath] || names[strings.ToLower(exeName)] {
			matched = true
		}
	} else if exeName != "" && names[strings.ToLower(exeName)] {
		matched = true
	}

	if mode == "whitelist" {
		return matched, exeName
	}
	// blacklist mode: block matched apps, allow others
	return !matched, exeName
}

func (c *SplitTunnelController) ShouldLogDrop(app string) bool {
	if app == "" {
		app = "unknown"
	}
	c.lastLogMu.Lock()
	defer c.lastLogMu.Unlock()
	now := time.Now()
	if t, ok := c.lastLogTime[app]; ok && now.Sub(t) < 20*time.Second {
		return false
	}
	c.lastLogTime[app] = now
	return true
}

func (c *SplitTunnelController) lookupSocketOwner(proto byte, srcIP uint32, srcPort uint16) (string, string) {
	key := (uint64(proto) << 16) | uint64(srcPort)
	now := time.Now()

	c.cacheMu.RLock()
	if ent, ok := c.portCache[key]; ok && now.Before(ent.expires) {
		c.cacheMu.RUnlock()
		return ent.exePath, ent.exeName
	}
	c.cacheMu.RUnlock()

	var pid uint32
	if proto == 6 {
		pid = findTCPOwnerPID(srcIP, srcPort)
	} else if proto == 17 {
		pid = findUDPOwnerPID(srcIP, srcPort)
	}
	if pid == 0 {
		return "", ""
	}

	exePath, exeName := c.resolvePID(pid)
	if exeName != "" {
		c.cacheMu.Lock()
		if len(c.portCache) > 2048 {
			c.portCache = make(map[uint64]cachedPortOwner)
		}
		c.portCache[key] = cachedPortOwner{
			exePath: exePath,
			exeName: exeName,
			expires: now.Add(2500 * time.Millisecond),
		}
		c.cacheMu.Unlock()
	}
	return exePath, exeName
}

func (c *SplitTunnelController) resolvePID(pid uint32) (string, string) {
	now := time.Now()
	c.cacheMu.RLock()
	if ent, ok := c.pidCache[pid]; ok && now.Before(ent.expires) {
		c.cacheMu.RUnlock()
		return ent.exePath, ent.exeName
	}
	c.cacheMu.RUnlock()

	p := queryProcessImagePath(pid)
	name := ""
	if p != "" {
		name = filepath.Base(p)
	}
	if name != "" {
		c.cacheMu.Lock()
		if len(c.pidCache) > 1024 {
			c.pidCache = make(map[uint32]cachedPortOwner)
		}
		c.pidCache[pid] = cachedPortOwner{
			exePath: p,
			exeName: name,
			expires: now.Add(15 * time.Second),
		}
		c.cacheMu.Unlock()
	}
	return p, name
}

func queryProcessImagePath(pid uint32) string {
	h, err := windows.OpenProcess(processQueryLimitedInf, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:size])
}

type mibTcpRowOwnerPid struct {
	State      uint32
	LocalAddr  uint32 // network byte order
	LocalPort  uint32 // port in low 16 bits, network byte order
	RemoteAddr uint32
	RemotePort uint32
	OwningPid  uint32
}

type mibUdpRowOwnerPid struct {
	LocalAddr uint32 // network byte order
	LocalPort uint32 // port in low 16 bits, network byte order
	OwningPid uint32
}

func htons(p uint16) uint16 {
	return (p>>8)&0xff | (p<<8)&0xff00
}

func htonl(v uint32) uint32 {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return binary.LittleEndian.Uint32(b[:])
}

func findTCPOwnerPID(srcIP uint32, srcPort uint16) uint32 {
	var size uint32
	_, _, _ = procGetExtendedTcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, afInet, tcpTableOwnerPidAll, 0)
	if size == 0 {
		return 0
	}
	buf := make([]byte, size+1024)
	size = uint32(len(buf))
	ret, _, _ := procGetExtendedTcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, afInet, tcpTableOwnerPidAll, 0)
	if ret != 0 {
		return 0
	}
	count := *(*uint32)(unsafe.Pointer(&buf[0]))
	wantPort := uint32(htons(srcPort))
	wantIP := htonl(srcIP)
	rowSize := unsafe.Sizeof(mibTcpRowOwnerPid{})
	var fallback uint32
	for i := uint32(0); i < count; i++ {
		off := 4 + uintptr(i)*rowSize
		if off+rowSize > uintptr(len(buf)) {
			break
		}
		row := (*mibTcpRowOwnerPid)(unsafe.Pointer(&buf[off]))
		if (row.LocalPort & 0xffff) == wantPort {
			if row.LocalAddr == wantIP {
				return row.OwningPid
			}
			if row.LocalAddr == 0 {
				fallback = row.OwningPid
			}
		}
	}
	return fallback
}

func findUDPOwnerPID(srcIP uint32, srcPort uint16) uint32 {
	var size uint32
	_, _, _ = procGetExtendedUdpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, afInet, udpTableOwnerPid, 0)
	if size == 0 {
		return 0
	}
	buf := make([]byte, size+1024)
	size = uint32(len(buf))
	ret, _, _ := procGetExtendedUdpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, afInet, udpTableOwnerPid, 0)
	if ret != 0 {
		return 0
	}
	count := *(*uint32)(unsafe.Pointer(&buf[0]))
	wantPort := uint32(htons(srcPort))
	wantIP := htonl(srcIP)
	rowSize := unsafe.Sizeof(mibUdpRowOwnerPid{})
	var fallback uint32
	for i := uint32(0); i < count; i++ {
		off := 4 + uintptr(i)*rowSize
		if off+rowSize > uintptr(len(buf)) {
			break
		}
		row := (*mibUdpRowOwnerPid)(unsafe.Pointer(&buf[off]))
		if (row.LocalPort & 0xffff) == wantPort {
			if row.LocalAddr == wantIP {
				return row.OwningPid
			}
			if row.LocalAddr == 0 {
				fallback = row.OwningPid
			}
		}
	}
	return fallback
}

// syncFirewallRules cleans up old DirectMesh split firewall rules and, in blacklist mode,
// adds Windows Firewall outbound block rules toward 10.1.16.0/24 for listed .exe paths
// so blacklisted apps fail fast on 10.1.16.x without waiting for timeouts.
func (c *SplitTunnelController) syncFirewallRules(mode string, apps []SplitAppRule) {
	// Clean previously managed rules
	cleanCmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command",
		`Get-NetFirewallRule -DisplayName "DirectMesh-Split-*" -ErrorAction SilentlyContinue | Remove-NetFirewallRule -ErrorAction SilentlyContinue`)
	_, _ = cleanCmd.CombinedOutput()

	if mode != "blacklist" {
		return
	}
	for i, a := range apps {
		if !strings.ContainsAny(a.Path, `\/`) {
			continue
		}
		ruleName := fmt.Sprintf("%s%d", fwRulePrefix, i+1)
		cmd := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
			"name="+ruleName,
			"dir=out",
			"action=block",
			"program="+a.Path,
			"remoteip=10.1.16.0/24",
			"enable=yes")
		_, _ = cmd.CombinedOutput()
	}
}

func CleanupSplitFirewallRules() {
	cleanCmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command",
		`Get-NetFirewallRule -DisplayName "DirectMesh-Split-*" -ErrorAction SilentlyContinue | Remove-NetFirewallRule -ErrorAction SilentlyContinue`)
	_, _ = cleanCmd.CombinedOutput()
}

// ListRunningApps returns deduplicated user-accessible running executables for the GUI app picker.
func ListRunningApps() []RunningAppInfo {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return nil
	}

	seen := make(map[string]bool)
	var list []RunningAppInfo
	for {
		p := queryProcessImagePath(pe.ProcessID)
		if p != "" {
			low := strings.ToLower(p)
			base := strings.ToLower(filepath.Base(p))
			// Filter out DirectMesh itself and noisy OS kernel/svchost processes
			if !seen[low] &&
				base != "directmesh.exe" &&
				base != "directmesh-core.exe" &&
				base != "svchost.exe" &&
				base != "conhost.exe" &&
				base != "csrss.exe" &&
				base != "lsass.exe" &&
				base != "services.exe" &&
				base != "wininit.exe" &&
				base != "smss.exe" &&
				base != "dwm.exe" &&
				base != "fontdrvhost.exe" &&
				base != "runtimebroker.exe" &&
				base != "sihost.exe" &&
				base != "taskhostw.exe" {
				seen[low] = true
				list = append(list, RunningAppInfo{
					Name: filepath.Base(p),
					Path: p,
				})
			}
		}
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	return list
}
