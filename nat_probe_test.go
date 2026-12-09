package main

import (
	"context"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/pion/stun/v4"
)

func TestParseTURNURLs(t *testing.T) {
	got := parseTURNURLs(
		"turn:turn1.example.com:3478, turn:turn2.example.com:3478?transport=tcp; invalid://bad; turns:bare.example.com:443",
		"turns:tls.example.com:443\nturns:tls2.example.com:443?transport=tcp\nturns:bare.example.com:443?transport=tcp\nturns:custom.example.com:443?foo=1",
	)
	want := []string{
		"turn:turn1.example.com:3478",
		"turn:turn2.example.com:3478?transport=tcp",
		"turns:bare.example.com:443?transport=tcp",
		"turns:tls.example.com:443?transport=tcp",
		"turns:tls2.example.com:443?transport=tcp",
		"turns:custom.example.com:443?foo=1&transport=tcp",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseTURNURLs mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}

	if empty := parseTURNURLs("http://example.com, turn:, turns://bad, turn::443, turn:has space:3478", ""); len(empty) != 0 {
		t.Fatalf("expected invalid TURN URLs to be rejected, got %#v", empty)
	}
}

func TestClassifyHostNAT(t *testing.T) {
	priv := []net.IP{net.ParseIP("192.168.1.10")}
	pub := []net.IP{net.ParseIP("203.0.113.5")}

	if info := classifyHostNAT(priv, nil, true); info.Type != "udp_blocked" || !info.HasIPv6 {
		t.Fatalf("expected udp_blocked + ipv6, got %+v", info)
	}

	if info := classifyHostNAT(pub, []*net.UDPAddr{{IP: net.ParseIP("203.0.113.5"), Port: 50000}}, false); info.Type != "open" {
		t.Fatalf("expected open NAT for matching public IPv4, got %+v", info)
	}

	cone := classifyHostNAT(priv, []*net.UDPAddr{
		{IP: net.ParseIP("198.51.100.10"), Port: 41234},
		{IP: net.ParseIP("198.51.100.10"), Port: 41234},
	}, true)
	if cone.Type != "cone" || cone.MappedPortConsistent == nil || !*cone.MappedPortConsistent || !cone.HasIPv6 {
		t.Fatalf("expected cone NAT with consistent port, got %+v", cone)
	}

	sym := classifyHostNAT(priv, []*net.UDPAddr{
		{IP: net.ParseIP("198.51.100.10"), Port: 41234},
		{IP: net.ParseIP("198.51.100.10"), Port: 41999},
	}, false)
	if sym.Type != "symmetric" || sym.MappedPortConsistent == nil || *sym.MappedPortConsistent {
		t.Fatalf("expected symmetric NAT with differing mapped ports, got %+v", sym)
	}

	partial := classifyHostNAT(priv, []*net.UDPAddr{{IP: net.ParseIP("198.51.100.10"), Port: 41234}}, false)
	if partial.Type != "cone" || partial.ProbedServers != 1 || partial.MappedPortConsistent != nil {
		t.Fatalf("expected single-server cone fallback, got %+v", partial)
	}
}

func startMockSTUNServer(t *testing.T, replyIP string, replyPort int) string {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatalf("listen mock stun failed: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := stun.Message{Raw: append([]byte(nil), buf[:n]...)}
			if err := req.Decode(); err != nil {
				continue
			}
			resp, err := stun.Build(&req, stun.BindingSuccess, &stun.XORMappedAddress{
				IP:   net.ParseIP(replyIP),
				Port: replyPort,
			})
			if err != nil {
				continue
			}
			_, _ = pc.WriteToUDP(resp.Raw, addr)
		}
	}()
	return pc.LocalAddr().String()
}

func TestProbeHostNATSingleSocket(t *testing.T) {
	ctx := context.Background()

	s1 := startMockSTUNServer(t, "198.51.100.20", 54321)
	s2Same := startMockSTUNServer(t, "198.51.100.20", 54321)
	s2Diff := startMockSTUNServer(t, "198.51.100.20", 54999)

	coneInfo := probeHostNAT(ctx, []string{s1, s2Same}, time.Second)
	if coneInfo.Type != "cone" || coneInfo.ProbedServers != 2 {
		t.Fatalf("expected cone from identical reflexive endpoints, got %+v", coneInfo)
	}

	symInfo := probeHostNAT(ctx, []string{s1, s2Diff}, time.Second)
	if symInfo.Type != "symmetric" || symInfo.ProbedServers != 2 {
		t.Fatalf("expected symmetric from differing reflexive ports, got %+v", symInfo)
	}

	if len(defaultSTUNServers) != 3 {
		t.Fatalf("expected compact list of 3 STUN servers, got %d: %v", len(defaultSTUNServers), defaultSTUNServers)
	}
}

func TestConfigEnableIPv6DefaultAndOverride(t *testing.T) {
	var def Config
	if !def.IsIPv6Enabled() {
		t.Fatal("expected IsIPv6Enabled to default to true when EnableIPv6 is nil")
	}
	f := false
	def.EnableIPv6 = &f
	if def.IsIPv6Enabled() {
		t.Fatal("expected IsIPv6Enabled to return false when explicitly disabled")
	}
}
