//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	TunAdapterName = "directmesh0"
	TunMTU         = 1280
)

type WinTunDevice struct {
	file   *os.File
	mu     sync.Mutex
	closed bool
}

type ifreq struct {
	Name  [16]byte
	Flags uint16
	_     [22]byte
}

const (
	iffTun    = 0x0001
	iffNoPi   = 0x1000
	tunsetiff = 0x400454ca
)

// OpenWinTun opens and configures a Linux L3 TUN interface using the standard
// wireguard-go / tailscale fd lifecycle:
// 1. syscall.Open raw fd BEFORE Go runtime epoll sees it
// 2. ioctl(TUNSETIFF) on raw fd
// 3. Bring interface UP & assign IP/route
// 4. syscall.SetNonblock(fd, true)
// 5. Wrap in os.NewFile so Go netpoller registers the fully-initialized TUN fd cleanly
func OpenWinTun(virtualIP string) (*WinTunDevice, error) {
	fd, err := syscall.Open("/dev/net/tun", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("打开 /dev/net/tun 失败（请使用 root / sudo 运行）: %w", err)
	}

	var req ifreq
	copy(req.Name[:], TunAdapterName)
	req.Flags = iffTun | iffNoPi
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(tunsetiff), uintptr(unsafe.Pointer(&req)))
	if errno != 0 {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("创建 Linux TUN 网卡失败: %w", errno)
	}

	if err := configureLinuxTunIP(TunAdapterName, virtualIP); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}

	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("设置 Linux TUN 非阻塞模式失败: %w", err)
	}

	f := os.NewFile(uintptr(fd), "/dev/net/tun")
	return &WinTunDevice{file: f}, nil
}

func findIPBinary() string {
	for _, p := range []string{"/usr/sbin/ip", "/sbin/ip", "/usr/bin/ip", "ip"} {
		if _, err := exec.LookPath(p); err == nil {
			return p
		}
	}
	return "ip"
}

func configureLinuxTunIP(ifaceName, virtualIP string) error {
	ipBin := findIPBinary()
	cmds := [][]string{
		{ipBin, "addr", "flush", "dev", ifaceName},
		{ipBin, "addr", "add", virtualIP + "/24", "dev", ifaceName},
		{ipBin, "link", "set", "dev", ifaceName, "mtu", fmt.Sprintf("%d", TunMTU), "up"},
		{ipBin, "route", "replace", "10.1.16.0/24", "dev", ifaceName, "metric", "500"},
	}
	for _, args := range cmds {
		cmd := exec.Command(args[0], args[1:]...)
		if out, err := cmd.CombinedOutput(); err != nil {
			if args[1] != "addr" || args[2] != "flush" {
				return fmt.Errorf("配置 Linux TUN 网卡失败 (%s): %v (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
		}
	}
	_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+ifaceName+"/rp_filter", []byte("0\n"), 0644)
	return nil
}

func (d *WinTunDevice) ReadPacket() ([]byte, error) {
	buf := make([]byte, 2048)
	for {
		d.mu.Lock()
		closed := d.closed
		f := d.file
		d.mu.Unlock()
		if closed || f == nil {
			return nil, errors.New("tun closed")
		}
		n, err := f.Read(buf)
		if err == nil {
			if n == 0 {
				continue
			}
			return buf[:n], nil
		}
		if errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) {
			continue
		}
		return nil, err
	}
}

func (d *WinTunDevice) WritePacket(pkt []byte) error {
	d.mu.Lock()
	if d.closed || d.file == nil {
		d.mu.Unlock()
		return errors.New("tun closed")
	}
	f := d.file
	d.mu.Unlock()
	_, err := f.Write(pkt)
	return err
}

func (d *WinTunDevice) Close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	f := d.file
	d.file = nil
	d.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}
