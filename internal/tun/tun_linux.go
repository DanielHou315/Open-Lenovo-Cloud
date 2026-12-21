//go:build linux

package tun

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

type linuxTUN struct {
	f    *os.File
	name string
}

// Open allocates a Linux /dev/net/tun L3 interface (requires CAP_NET_ADMIN / root).
func Open(desiredName string) (Device, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("linux open /dev/net/tun: %w (CAP_NET_ADMIN required)", err)
	}
	var ifr [40]byte
	if desiredName != "" {
		copy(ifr[:16], desiredName)
	}
	// IFF_TUN (0x0001) | IFF_NO_PI (0x1000) = 0x1001
	ifr[16] = 0x01
	ifr[17] = 0x10
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(unix.TUNSETIFF), uintptr(unsafe.Pointer(&ifr[0])))
	if errno != 0 {
		unix.Close(fd)
		return nil, fmt.Errorf("linux TUNSETIFF: %w", errno)
	}
	name := strings.TrimRight(string(ifr[:16]), "\x00")
	// Non-blocking, so that Close interrupts a pending read.
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("linux TUN nonblock: %w", err)
	}
	return &linuxTUN{f: os.NewFile(uintptr(fd), "/dev/net/tun"), name: name}, nil
}

func (l *linuxTUN) Name() string { return l.name }

func (l *linuxTUN) ReadIPv4(buf []byte) (int, error) {
	return l.f.Read(buf)
}

func (l *linuxTUN) WriteIPv4(pkt []byte) error {
	_, err := l.f.Write(pkt)
	return err
}

func (l *linuxTUN) Configure(clientVIP, _ net.IP, routes []net.IPNet, mtu int) error {
	if mtu <= 0 {
		mtu = 1400
	}
	if out, err := exec.Command("ip", "addr", "replace", clientVIP.String()+"/8", "dev", l.name).CombinedOutput(); err != nil {
		return fmt.Errorf("ip addr %s: %w: %s", l.name, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("ip", "link", "set", "dev", l.name, "mtu", fmt.Sprintf("%d", mtu), "up").CombinedOutput(); err != nil {
		return fmt.Errorf("ip link %s: %w: %s", l.name, err, strings.TrimSpace(string(out)))
	}
	for _, r := range routes {
		if out, err := exec.Command("ip", "route", "replace", r.String(), "dev", l.name).CombinedOutput(); err != nil {
			return fmt.Errorf("ip route %s: %w: %s", r.String(), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (l *linuxTUN) Close() error {
	return l.f.Close()
}
