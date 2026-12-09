package main

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/stun/v4"
)

const (
	natProbeTimeout  = 2500 * time.Millisecond
	natProbeCacheTTL = 5 * time.Minute
)

var (
	defaultSTUNServers = []string{
		"stun:stun.cloudflare.com:3478",
		"stun:stun.l.google.com:19302",
		"stun:stun1.l.google.com:19302",
	}
	defaultNATProbeServers = []string{
		"stun.cloudflare.com:3478",
		"stun.l.google.com:19302",
	}
)

// HostNATInfo describes the host machine's detected IPv4 NAT mapping behavior
// and global IPv6 availability (RFC 5780 single-socket dual-STUN probe).
type HostNATInfo struct {
	Type                 string `json:"type"` // "open" | "cone" | "symmetric" | "udp_blocked"
	HasIPv6              bool   `json:"has_ipv6"`
	ProbedServers        int    `json:"probed_servers"`
	MappedPortConsistent *bool  `json:"mapped_port_consistent,omitempty"`
	CheckedAtUnix        int64  `json:"checked_at_unix,omitempty"`
}

var (
	natCacheMu       sync.Mutex
	natCacheValue    HostNATInfo
	natCacheExpiry   time.Time
	natProbeInFlight chan struct{}
)

// parseTURNURLs splits, validates, normalizes, and deduplicates TURN / TURN-over-TLS URIs.
// Any valid "turns:" URI without an explicit transport parameter receives "?transport=tcp" (or "&transport=tcp").
func parseTURNURLs(turnServer, turnTLSServer string) []string {
	var result []string
	seen := make(map[string]struct{})

	appendFrom := func(raw string) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		parts := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r'
		})
		for _, part := range parts {
			entry := strings.TrimSpace(part)
			if entry == "" || strings.ContainsAny(entry, " \t") {
				continue
			}
			lower := strings.ToLower(entry)
			var isTLS bool
			var rest string
			switch {
			case strings.HasPrefix(lower, "turns:"):
				isTLS = true
				rest = entry[len("turns:"):]
			case strings.HasPrefix(lower, "turn:"):
				rest = entry[len("turn:"):]
			default:
				continue
			}
			hostPart := rest
			if qIdx := strings.IndexByte(hostPart, '?'); qIdx >= 0 {
				hostPart = hostPart[:qIdx]
			}
			if strings.TrimSpace(hostPart) == "" || strings.HasPrefix(hostPart, "//") || strings.HasPrefix(hostPart, ":") {
				continue
			}
			if isTLS && !strings.Contains(strings.ToLower(rest), "transport=") {
				if strings.ContainsRune(entry, '?') {
					entry += "&transport=tcp"
				} else {
					entry += "?transport=tcp"
				}
			}
			key := strings.ToLower(entry)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			result = append(result, entry)
		}
	}

	appendFrom(turnServer)
	appendFrom(turnTLSServer)
	return result
}

func collectLocalUnicastIPv4s() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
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
			if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() {
				out = append(out, ip4)
			}
		}
	}
	return out
}

// classifyHostNAT categorizes IPv4 NAT mapping from reflexive endpoints observed
// over the exact same local UDP4 socket against distinct STUN servers.
func classifyHostNAT(localAddrs []net.IP, mapped []*net.UDPAddr, hasIPv6 bool) HostNATInfo {
	info := HostNATInfo{
		HasIPv6:       hasIPv6,
		ProbedServers: len(mapped),
		CheckedAtUnix: time.Now().Unix(),
	}
	if len(mapped) == 0 {
		info.Type = "udp_blocked"
		return info
	}
	first := mapped[0]
	if first != nil && first.IP != nil && !IsPrivateOrLocalIP(first.IP) {
		for _, loc := range localAddrs {
			if loc != nil && loc.Equal(first.IP) {
				consistent := true
				info.Type = "open"
				info.MappedPortConsistent = &consistent
				return info
			}
		}
	}
	if len(mapped) >= 2 && mapped[0] != nil && mapped[1] != nil {
		same := mapped[0].IP.Equal(mapped[1].IP) && mapped[0].Port == mapped[1].Port
		info.MappedPortConsistent = &same
		if same {
			info.Type = "cone"
		} else {
			info.Type = "symmetric"
		}
		return info
	}
	info.Type = "cone"
	return info
}

// probeHostNAT queries multiple STUN servers from a single ephemeral udp4 socket
// using pion/stun/v4 Binding Requests to detect endpoint-independent vs symmetric mapping.
func probeHostNAT(ctx context.Context, servers []string, timeout time.Duration) HostNATInfo {
	hasIPv6 := len(GetGlobalIPv6Addresses()) > 0
	if len(servers) == 0 {
		return classifyHostNAT(nil, nil, hasIPv6)
	}
	if timeout <= 0 {
		timeout = natProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	deadline, _ := probeCtx.Deadline()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return classifyHostNAT(nil, nil, hasIPv6)
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)

	stopOnCancel := context.AfterFunc(probeCtx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopOnCancel()

	type pendingProbe struct {
		dst *net.UDPAddr
		raw []byte
	}
	pending := make(map[[stun.TransactionIDSize]byte]*pendingProbe, len(servers))
	resolver := &net.Resolver{}

	for _, srv := range servers {
		host, portStr, splitErr := net.SplitHostPort(srv)
		if splitErr != nil {
			continue
		}
		ips, resErr := resolver.LookupIP(probeCtx, "ip4", host)
		if resErr != nil || len(ips) == 0 {
			continue
		}
		port, portErr := net.LookupPort("udp", portStr)
		if portErr != nil {
			continue
		}
		msg, buildErr := stun.Build(stun.TransactionID, stun.BindingRequest)
		if buildErr != nil {
			continue
		}
		rawCopy := append([]byte(nil), msg.Raw...)
		p := &pendingProbe{
			dst: &net.UDPAddr{IP: ips[0].To4(), Port: port},
			raw: rawCopy,
		}
		pending[msg.TransactionID] = p
		_, _ = conn.WriteToUDP(p.raw, p.dst)
	}

	if len(pending) == 0 {
		return classifyHostNAT(nil, nil, hasIPv6)
	}

	var mapped []*net.UDPAddr
	buf := make([]byte, 1500)
	retransmitted := false
	retransmitAt := time.Now().Add(450 * time.Millisecond)

	for len(pending) > 0 && probeCtx.Err() == nil {
		readDeadline := deadline
		if !retransmitted && retransmitAt.Before(readDeadline) {
			readDeadline = retransmitAt
		}
		_ = conn.SetReadDeadline(readDeadline)

		n, _, readErr := conn.ReadFromUDP(buf)
		if readErr != nil {
			if ne, ok := readErr.(net.Error); ok && ne.Timeout() && !retransmitted && time.Now().Before(deadline) {
				retransmitted = true
				for _, p := range pending {
					_, _ = conn.WriteToUDP(p.raw, p.dst)
				}
				continue
			}
			break
		}

		resp := stun.Message{Raw: append([]byte(nil), buf[:n]...)}
		if err := resp.Decode(); err != nil {
			continue
		}
		if _, ok := pending[resp.TransactionID]; !ok {
			continue
		}
		var xorAddr stun.XORMappedAddress
		if err := xorAddr.GetFrom(&resp); err != nil {
			var mappedAddr stun.MappedAddress
			if mErr := mappedAddr.GetFrom(&resp); mErr != nil {
				continue
			}
			mapped = append(mapped, &net.UDPAddr{IP: append(net.IP(nil), mappedAddr.IP...), Port: mappedAddr.Port})
		} else {
			mapped = append(mapped, &net.UDPAddr{IP: append(net.IP(nil), xorAddr.IP...), Port: xorAddr.Port})
		}
		delete(pending, resp.TransactionID)
	}

	return classifyHostNAT(collectLocalUnicastIPv4s(), mapped, hasIPv6)
}

// PeekCachedHostNATInfo returns a copy of the cached host NAT classification if still fresh, or nil.
func PeekCachedHostNATInfo() *HostNATInfo {
	natCacheMu.Lock()
	defer natCacheMu.Unlock()
	if natCacheValue.Type != "" && time.Now().Before(natCacheExpiry) {
		copyVal := natCacheValue
		return &copyVal
	}
	return nil
}

// GetCachedHostNATInfo returns a 5-minute cached RFC 5780 host NAT probe result, coalescing concurrent callers.
func GetCachedHostNATInfo(ctx context.Context) HostNATInfo {
	for {
		natCacheMu.Lock()
		if natCacheValue.Type != "" && time.Now().Before(natCacheExpiry) {
			val := natCacheValue
			natCacheMu.Unlock()
			return val
		}
		waitCh := natProbeInFlight
		if waitCh == nil {
			waitCh = make(chan struct{})
			natProbeInFlight = waitCh
			natCacheMu.Unlock()

			info := probeHostNAT(ctx, defaultNATProbeServers, natProbeTimeout)

			natCacheMu.Lock()
			if ctx.Err() == nil || info.ProbedServers > 0 {
				natCacheValue = info
				natCacheExpiry = time.Now().Add(natProbeCacheTTL)
			}
			close(waitCh)
			natProbeInFlight = nil
			natCacheMu.Unlock()
			return info
		}
		natCacheMu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return HostNATInfo{Type: "udp_blocked", HasIPv6: len(GetGlobalIPv6Addresses()) > 0}
		}
	}
}
