//go:build windows

package main

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"golang.zx2c4.com/wintun"
)

const (
	TunAdapterName = "DirectMesh"
	TunMTU         = 1280
)

type WinTunDevice struct {
	adapter   *wintun.Adapter
	session   wintun.Session
	sessionMu sync.RWMutex
	closed    bool
}

func OpenWinTun(virtualIP string) (*WinTunDevice, error) {
	adapter, err := wintun.CreateAdapter(TunAdapterName, "DirectMesh", nil)
	if err != nil {
		// Try opening existing adapter if creation collided
		adapter, err = wintun.OpenAdapter(TunAdapterName)
		if err != nil {
			return nil, fmt.Errorf("创建 Wintun 虚拟网卡失败（请以管理员身份运行，且确保 wintun.dll 在程序目录）: %w", err)
		}
	}

	session, err := adapter.StartSession(0x400000) // 4 MiB ring buffer
	if err != nil {
		_ = adapter.Close()
		return nil, fmt.Errorf("启动 Wintun 会话失败: %w", err)
	}

	if err := configureWinTunIP(TunAdapterName, virtualIP); err != nil {
		session.End()
		_ = adapter.Close()
		return nil, err
	}

	return &WinTunDevice{
		adapter: adapter,
		session: session,
	}, nil
}

func configureWinTunIP(ifaceName, virtualIP string) error {
	cmd1 := exec.Command("netsh", "interface", "ipv4", "set", "address",
		fmt.Sprintf("name=%s", ifaceName), "source=static",
		fmt.Sprintf("address=%s", virtualIP), "mask=255.255.255.0", "gateway=none")
	if out, err := cmd1.CombinedOutput(); err != nil {
		return fmt.Errorf("配置虚拟网卡 IP 失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	// Crucial: Wintun reports 100Gbps link speed, causing Windows Automatic Metric to assign
	// InterfaceMetric=5 (higher priority than physical Wi-Fi/Ethernet!). Force a high metric (500)
	// so non-DirectMesh apps, broadcasts, and default outbound sockets NEVER prefer DirectMesh.
	cmdMetric4 := exec.Command("netsh", "interface", "ipv4", "set", "interface",
		fmt.Sprintf("interface=%s", ifaceName), "metric=500", "store=active")
	_, _ = cmdMetric4.CombinedOutput()
	cmdMetric6 := exec.Command("netsh", "interface", "ipv6", "set", "interface",
		fmt.Sprintf("interface=%s", ifaceName), "metric=500", "store=active")
	_, _ = cmdMetric6.CombinedOutput()

	cmd2 := exec.Command("netsh", "interface", "ipv4", "set", "subinterface",
		ifaceName, fmt.Sprintf("mtu=%d", TunMTU), "store=active")
	_, _ = cmd2.CombinedOutput()
	return nil
}

func (d *WinTunDevice) ReadPacket() ([]byte, error) {
	for {
		d.sessionMu.RLock()
		if d.closed {
			d.sessionMu.RUnlock()
			return nil, errors.New("tun closed")
		}
		pkt, err := d.session.ReceivePacket()
		if err == nil {
			cp := make([]byte, len(pkt))
			copy(cp, pkt)
			d.session.ReleaseReceivePacket(pkt)
			d.sessionMu.RUnlock()
			return cp, nil
		}
		waitEvent := d.session.ReadWaitEvent()
		d.sessionMu.RUnlock()

		// Wait briefly outside lock so Close() can acquire sessionMu.Lock() cleanly
		waitForEvent(waitEvent, 120)
	}
}

func (d *WinTunDevice) WritePacket(pkt []byte) error {
	d.sessionMu.RLock()
	defer d.sessionMu.RUnlock()
	if d.closed {
		return errors.New("tun closed")
	}

	buf, err := d.session.AllocateSendPacket(len(pkt))
	if err != nil {
		return err
	}
	copy(buf, pkt)
	d.session.SendPacket(buf)
	return nil
}

func (d *WinTunDevice) Close() {
	d.sessionMu.Lock()
	if d.closed {
		d.sessionMu.Unlock()
		return
	}
	d.closed = true
	d.session.End()
	_ = d.adapter.Close()
	d.sessionMu.Unlock()
}
