package main

import (
	"net"
	"strings"
)

// IsPrivateIPv4 checks if an IP belongs to private IPv4 ranges (RFC 1918):
// 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16.
func IsPrivateIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 10.0.0.0/8
	if ip4[0] == 10 {
		return true
	}
	// 172.16.0.0/12 -> 172.16.0.0 - 172.31.255.255
	if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
		return true
	}
	// 192.168.0.0/16
	if ip4[0] == 192 && ip4[1] == 168 {
		return true
	}
	return false
}

// IsPrivateOrLocalIP reports whether ip is strictly loopback, link-local,
// RFC 1918 IPv4, or IPv6 ULA (fc00::/7). Global IPv6 (2000::/3) and public IPv4 return false.
func IsPrivateOrLocalIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() {
		return true
	}
	return IsPrivateIPv4(ip)
}

func isPrivateOrLocalAddressStr(addr string) bool {
	s := strings.TrimSpace(addr)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if zoneIdx := strings.IndexByte(s, '%'); zoneIdx >= 0 {
		s = s[:zoneIdx]
	}
	if s == "" {
		return false
	}
	if strings.HasSuffix(strings.ToLower(s), ".local") {
		return true
	}
	return IsPrivateOrLocalIP(net.ParseIP(s))
}

// isVirtualInterfaceName checks if interface name belongs to common virtual/container adapters.
func isVirtualInterfaceName(name string) bool {
	lower := strings.ToLower(name)
	virtualKeywords := []string{
		"vethernet", "wsl", "hyper-v", "virtualbox", "vbox", "vmnet",
		"docker", "tailscale", "zerotier", "tap", "tun", "loopback", "bluetooth",
	}
	for _, kw := range virtualKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// hasPhysicalInterface reports whether the host has at least one active, non-loopback,
// non-virtual network adapter with a unicast non-link-local IP address.
// On VM/cloud hosts exposing only virtual adapters it returns false so ICE does not filter everything out.
func hasPhysicalInterface() bool {
	interfaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isVirtualInterfaceName(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			if ip.To4() != nil || ip.IsGlobalUnicast() {
				return true
			}
		}
	}
	return false
}

// GetGlobalIPv6Addresses returns active global unicast IPv6 addresses (excluding loopback, link-local, and ULA),
// preferring physical network adapters and falling back to virtual interfaces if none are present.
func GetGlobalIPv6Addresses() []string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var physical []string
	var virtual []string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		isVirtual := isVirtualInterfaceName(iface.Name)
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.To4() != nil {
				continue
			}
			if ip.IsGlobalUnicast() && !IsPrivateOrLocalIP(ip) {
				if !isVirtual {
					physical = append(physical, ip.String())
				} else {
					virtual = append(virtual, ip.String())
				}
			}
		}
	}
	if len(physical) > 0 {
		return physical
	}
	return virtual
}

// GetLocalIPv4Addresses returns active IPv4 addresses belonging to real physical network adapters.
func GetLocalIPv4Addresses() []string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var physicalIPs []string
	var virtualIPs []string

	for _, iface := range interfaces {
		// Filter out down or loopback interfaces
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		isVirtual := isVirtualInterfaceName(iface.Name)

		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}

			if ip == nil || ip.IsLoopback() {
				continue
			}

			ip4 := ip.To4()
			if ip4 == nil {
				continue
			}

			// Only consider RFC 1918 private addresses
			if IsPrivateIPv4(ip4) {
				ipStr := ip4.String()
				if !isVirtual {
					physicalIPs = append(physicalIPs, ipStr)
				} else {
					virtualIPs = append(virtualIPs, ipStr)
				}
			}
		}
	}

	// Prefer physical adapter IPs, but fallback to any private IP if none found
	if len(physicalIPs) > 0 {
		return physicalIPs
	}
	return virtualIPs
}

// GetPrimaryLocalIP returns the best candidate for the local LAN IP address.
func GetPrimaryLocalIP() string {
	ips := GetLocalIPv4Addresses()
	if len(ips) > 0 {
		// Sort preference: 192.168.x.x > 10.x.x.x > others
		for _, ip := range ips {
			if strings.HasPrefix(ip, "192.168.") {
				return ip
			}
		}
		return ips[0]
	}

	// Fallback via UDP dial method (does not actually send packets)
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err == nil {
		defer conn.Close()
		localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
		if ok && localAddr.IP.To4() != nil && IsPrivateIPv4(localAddr.IP) {
			return localAddr.IP.String()
		}
	}

	return "127.0.0.1"
}

// AdapterInfo holds information about network adapter for Wake-on-LAN and LAN connection.
type AdapterInfo struct {
	Name       string
	MACAddress string
	IPAddress  string
}

// GetPrimaryAdapterInfo locates the active physical network adapter with MAC and IP for WoL.
func GetPrimaryAdapterInfo() AdapterInfo {
	primaryIP := GetPrimaryLocalIP()
	info := AdapterInfo{
		Name:       "Ethernet",
		IPAddress:  primaryIP,
		MACAddress: "00:00:00:00:00:00",
	}

	interfaces, err := net.Interfaces()
	if err != nil {
		return info
	}

	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isVirtualInterfaceName(iface.Name) {
			continue
		}
		if len(iface.HardwareAddr) == 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && ip.To4() != nil && ip.To4().String() == primaryIP {
				info.Name = iface.Name
				info.MACAddress = strings.ToUpper(iface.HardwareAddr.String())
				return info
			}
		}

		if info.MACAddress == "00:00:00:00:00:00" && len(iface.HardwareAddr) == 6 {
			info.Name = iface.Name
			info.MACAddress = strings.ToUpper(iface.HardwareAddr.String())
		}
	}

	return info
}
