//go:build windows

package main

import (
	"fmt"
	"net"
	"sync"
	"syscall"
	"unsafe"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	// DSCP_AF41 (34 / 0x22): Assured Forwarding 41 (RFC 2597 / RFC 8837).
	// TOS byte: 34 << 2 = 136 (0x88).
	// Mapped by Wi-Fi Multimedia (WMM / 802.11e) access points directly to AC_VI (Video Access Category),
	// granting prioritized airtime access (AIFS=2, CWmin=7, TXOP > 3ms) without bufferbloat.
	DSCP_AF41 = 34

	// DSCP_EF (46 / 0x2E): Expedited Forwarding (Voice / Audio, WMM AC_VO).
	// TOS byte: 46 << 2 = 184 (0xB8).
	DSCP_EF = 46

	// IPV6_TCLASS in Windows Winsock ws2ipdef.h
	IPV6_TCLASS = 39

	// DefaultWebRTCUDPSocketBufferBytes configures 2 MiB SO_SNDBUF/SO_RCVBUF on WebRTC UDP sockets
	// so 1080p60 IDR bursts (85-150 KB) never overflow Windows' default 64 KB socket buffer.
	DefaultWebRTCUDPSocketBufferBytes = 2 * 1024 * 1024
)

var (
	qwave               = syscall.NewLazyDLL("qwave.dll")
	procQOSCreateHandle = qwave.NewProc("QOSCreateHandle")
	procQOSCloseHandle  = qwave.NewProc("QOSCloseHandle")

	qosGlobalHandle windows.Handle
	qosOnce         sync.Once
)

type qosVersion struct {
	Major uint16
	Minor uint16
}

// configureWindowsQoSRegistry checks and configures HKLM DisableUserTOSSetting to 0.
// This allows user-mode Windows applications to set DSCP / TOS on sockets without requiring Active Directory Group Policy.
func configureWindowsQoSRegistry() {
	key, err := registry.OpenKey(
		registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\Tcpip\Parameters`,
		registry.QUERY_VALUE|registry.SET_VALUE,
	)
	if err != nil {
		// Non-admin process or restricted key access; skip silently
		return
	}
	defer key.Close()

	val, _, err := key.GetIntegerValue("DisableUserTOSSetting")
	if err != nil || val != 0 {
		err = key.SetDWordValue("DisableUserTOSSetting", 0)
		if err == nil {
			logToFile("[QoS] Реестр Windows настроен: DisableUserTOSSetting = 0 (разрешена маркировка TOS/DSCP)")
		}
	}
}

// initWindowsQoS initializes Windows QoS subsystems (QWAVE and registry parameters).
func initWindowsQoS() {
	qosOnce.Do(func() {
		// 1. Configure registry to enable user-mode socket TOS if possible
		configureWindowsQoSRegistry()

		// 2. Initialize QWAVE (Quality Windows Audio/Video Experience)
		if qwave.Load() == nil {
			ver := qosVersion{Major: 1, Minor: 0}
			var h windows.Handle
			r, _, _ := procQOSCreateHandle.Call(uintptr(unsafe.Pointer(&ver)), uintptr(unsafe.Pointer(&h)))
			if r != 0 && h != 0 {
				qosGlobalHandle = h
				logToFile("[QoS] Windows QWAVE API (Quality Windows Audio/Video Experience) успешно инициализирован")
			}
		}

		logToFile(fmt.Sprintf("[QoS] Wi-Fi QoS / DSCP маркировка активирована: DSCP %d (AF41, WMM AC_VI, TOS=0x%02X)", DSCP_AF41, DSCP_AF41<<2))
	})
}

// GetOptimalDSCP returns the recommended QoS DSCP priority level for WebRTC video streams.
// DSCP 34 (AF41 - Assured Forwarding 41) maps to WMM AC_VI (Video) per RFC 8837, avoiding
// AC_VO aggregation throttling on high-bitrate Wi-Fi video streams.
func GetOptimalDSCP() int {
	return DSCP_AF41
}

// applySocketDSCP configures the IP Type of Service (ToS) / Differentiated Services Code Point (DSCP)
// and IPv6 Traffic Class on a raw socket handle.
func applySocketDSCP(conn interface{}, dscp int) error {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return fmt.Errorf("connection does not implement syscall.Conn")
	}

	rawConn, err := sc.SyscallConn()
	if err != nil {
		return err
	}

	tos := dscp << 2
	var setErr error
	err = rawConn.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		// 1. IPv4 Type of Service (TOS) / DSCP
		errIPv4 := windows.SetsockoptInt(h, windows.IPPROTO_IP, windows.IP_TOS, tos)

		// 2. IPv6 Traffic Class / DSCP
		errIPv6 := windows.SetsockoptInt(h, windows.IPPROTO_IPV6, IPV6_TCLASS, tos)

		if errIPv4 != nil && errIPv6 != nil {
			setErr = errIPv4
		}
	})
	if err != nil {
		return err
	}
	return setErr
}

// applySocketBuffers enlarges SO_SNDBUF and SO_RCVBUF on a raw UDP socket handle
// to prevent kernel socket drops during 1080p60 IDR frame bursts.
func applySocketBuffers(conn interface{}, bufBytes int) error {
	if bufBytes <= 0 {
		return nil
	}
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return fmt.Errorf("connection does not implement syscall.Conn")
	}
	rawConn, err := sc.SyscallConn()
	if err != nil {
		return err
	}
	var setErr error
	err = rawConn.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		errSnd := windows.SetsockoptInt(h, windows.SOL_SOCKET, windows.SO_SNDBUF, bufBytes)
		errRcv := windows.SetsockoptInt(h, windows.SOL_SOCKET, windows.SO_RCVBUF, bufBytes)
		if errSnd != nil && errRcv != nil {
			setErr = errSnd
		}
	})
	if err != nil {
		return err
	}
	return setErr
}

// QoSNet wraps pion transport.Net to ensure all UDP sockets created for WebRTC ICE gathering
// and media transport are tagged with the desired DSCP QoS marking.
type QoSNet struct {
	transport.Net
	dscp int
}

// NewQoSNet creates a new QoSNet wrapping stdnet.Net with the given DSCP value.
func NewQoSNet(dscp int) (*QoSNet, error) {
	stdNet, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &QoSNet{
		Net:  stdNet,
		dscp: dscp,
	}, nil
}

// ListenPacket wraps stdnet.ListenPacket and applies DSCP socket marking.
func (q *QoSNet) ListenPacket(network string, address string) (net.PacketConn, error) {
	conn, err := q.Net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	_ = applySocketDSCP(conn, q.dscp)
	_ = applySocketBuffers(conn, DefaultWebRTCUDPSocketBufferBytes)
	return conn, nil
}

// ListenUDP wraps stdnet.ListenUDP and applies DSCP socket marking.
func (q *QoSNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	conn, err := q.Net.ListenUDP(network, locAddr)
	if err != nil {
		return nil, err
	}
	_ = applySocketDSCP(conn, q.dscp)
	_ = applySocketBuffers(conn, DefaultWebRTCUDPSocketBufferBytes)
	return conn, nil
}

// DialUDP wraps stdnet.DialUDP and applies DSCP socket marking.
func (q *QoSNet) DialUDP(network string, laddr, raddr *net.UDPAddr) (transport.UDPConn, error) {
	conn, err := q.Net.DialUDP(network, laddr, raddr)
	if err != nil {
		return nil, err
	}
	_ = applySocketDSCP(conn, q.dscp)
	_ = applySocketBuffers(conn, DefaultWebRTCUDPSocketBufferBytes)
	return conn, nil
}
