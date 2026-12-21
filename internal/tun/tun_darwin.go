//go:build darwin

package tun

import (
	"encoding/binary"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	utunControlName = "com.apple.net.utun_control"
	sysprotoControl = 2
	utunOptIfname   = 2
)

type darwinTUN struct {
	fd   int
	name string
}

// Open allocates the next available macOS utunN interface (requires root / sudo).
func Open(_ string) (Device, error) {
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
	if err != nil {
		return nil, fmt.Errorf("darwin utun socket: %w (root required)", err)
	}

	ctlInfo := &unix.CtlInfo{}
	copy(ctlInfo.Name[:], utunControlName)
	if err := unix.IoctlCtlInfo(fd, ctlInfo); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("darwin utun CTLIOCGINFO: %w", err)
	}

	addr := &unix.SockaddrCtl{
		ID:   ctlInfo.Id,
		Unit: 0, // kernel assigns next available utunN
	}
	if err := unix.Connect(fd, addr); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("darwin utun connect: %w (root required)", err)
	}

	var ifname [32]byte
	ifnameLen := uint32(len(ifname))
	_, _, errno := syscall.Syscall6(
		syscall.SYS_GETSOCKOPT,
		uintptr(fd),
		uintptr(sysprotoControl),
		uintptr(utunOptIfname),
		uintptr(unsafe.Pointer(&ifname[0])),
		uintptr(unsafe.Pointer(&ifnameLen)),
		0,
	)
	if errno != 0 {
		unix.Close(fd)
		return nil, fmt.Errorf("darwin utun getsockopt UTUN_OPT_IFNAME: %w", errno)
	}
	name := strings.TrimRight(string(ifname[:ifnameLen]), "\x00")
	return &darwinTUN{fd: fd, name: name}, nil
}

func (d *darwinTUN) Name() string { return d.name }

func (d *darwinTUN) ReadIPv4(buf []byte) (int, error) {
	tmp := make([]byte, 4+len(buf))
	n, err := unix.Read(d.fd, tmp)
	if err != nil {
		return 0, err
	}
	if n <= 4 {
		return 0, nil
	}
	af := binary.BigEndian.Uint32(tmp[:4])
	if af != unix.AF_INET {
		return 0, nil
	}
	copy(buf, tmp[4:n])
	return n - 4, nil
}

func (d *darwinTUN) WriteIPv4(pkt []byte) error {
	tmp := make([]byte, 4+len(pkt))
	binary.BigEndian.PutUint32(tmp[:4], unix.AF_INET)
	copy(tmp[4:], pkt)
	_, err := unix.Write(d.fd, tmp)
	return err
}

func (d *darwinTUN) Configure(clientVIP, gatewayVIP net.IP, routes []net.IPNet, mtu int) error {
	if mtu <= 0 {
		mtu = 1400
	}
	peer := gatewayVIP
	if peer == nil {
		peer = clientVIP
	}
	if out, err := exec.Command("ifconfig", d.name, "inet", clientVIP.String(), peer.String(), "mtu", fmt.Sprintf("%d", mtu), "up").CombinedOutput(); err != nil {
		return fmt.Errorf("ifconfig %s: %w: %s", d.name, err, strings.TrimSpace(string(out)))
	}
	for _, r := range routes {
		_ = exec.Command("route", "-n", "delete", "-net", r.String()).Run()
		if out, err := exec.Command("route", "-n", "add", "-net", r.String(), "-interface", d.name).CombinedOutput(); err != nil {
			return fmt.Errorf("route add %s: %w: %s", r.String(), err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (d *darwinTUN) Close() error {
	return unix.Close(d.fd)
}
