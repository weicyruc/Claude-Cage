package managedproxy

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func stubUplinkCandidates(t *testing.T, list []UplinkCandidate, err error) {
	t.Helper()
	old := uplinkCandidates
	t.Cleanup(func() { uplinkCandidates = old })
	uplinkCandidates = func(context.Context) ([]UplinkCandidate, error) { return list, err }
}

func TestPreferredInterfaceRoundTrip(t *testing.T) {
	// Start from a non-existent directory so SetPreferredInterface exercises
	// private directory creation through Write -> host.EnsurePrivateDir.
	dir := filepath.Join(t.TempDir(), "nested", "proxy")
	if got := PreferredInterface(dir); got != "" {
		t.Fatalf("no file: got %q, want automatic", got)
	}
	if err := SetPreferredInterface(dir, "en1"); err != nil {
		t.Fatal(err)
	}
	if got := PreferredInterface(dir); got != "en1" {
		t.Fatalf("got %q, want en1", got)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && dirInfo.Mode().Perm()&0o077 != 0 {
		t.Fatalf("preference directory must be private: %v", dirInfo.Mode())
	}
	info, err := os.Stat(filepath.Join(dir, uplinkFile))
	if err != nil {
		t.Fatal(err)
	}
	// Unix permission bits only; Windows reports 0666 for every regular file.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("preference file must be private: %v", info.Mode())
	}
	if err := SetPreferredInterface(dir, ""); err != nil {
		t.Fatal(err)
	}
	if got := PreferredInterface(dir); got != "" {
		t.Fatalf("after clearing: got %q", got)
	}
	if err := SetPreferredInterface(dir, ""); err != nil {
		t.Fatalf("clearing twice must not fail: %v", err)
	}
	for _, bad := range []string{"../en0", "en0\n", " en0", "a/b", "a\\b", string(make([]byte, 300))} {
		if SetPreferredInterface(dir, bad) == nil {
			t.Errorf("invalid name %q accepted", bad)
		}
	}
	// A tampered file is treated as automatic, never as an odd interface name.
	_ = os.WriteFile(filepath.Join(dir, uplinkFile), []byte(`{"interface":"en0\u0000x"}`), 0600)
	if got := PreferredInterface(dir); got != "" {
		t.Fatalf("tampered file: got %q", got)
	}
}

func TestUplinkPinnedNeverFallsBack(t *testing.T) {
	dir := t.TempDir()
	autoCalls := 0
	auto := func(context.Context) (string, error) { autoCalls++; return "en0", nil }

	// Nothing pinned: automatic selection.
	if got, err := uplinkWith(t.Context(), dir, auto); err != nil || got != "en0" || autoCalls != 1 {
		t.Fatalf("automatic: %q %v calls=%d", got, err, autoCalls)
	}

	if err := SetPreferredInterface(dir, "en1"); err != nil {
		t.Fatal(err)
	}
	stubUplinkCandidates(t, []UplinkCandidate{{Name: "en0", Label: "Ethernet", Available: true}, {Name: "en1", Label: "Wi-Fi", Available: true}}, nil)
	if got, err := uplinkWith(t.Context(), dir, auto); err != nil || got != "en1" {
		t.Fatalf("pinned and available: %q %v", got, err)
	}

	// Pinned interface down: error, and the default uplink is NOT used.
	stubUplinkCandidates(t, []UplinkCandidate{{Name: "en0", Available: true}, {Name: "en1", Label: "Wi-Fi"}}, nil)
	autoCalls = 0
	got, err := uplinkWith(t.Context(), dir, auto)
	if !errors.Is(err, ErrUplinkUnavailable) || got != "" || autoCalls != 0 {
		t.Fatalf("pinned and down: got %q err %v autoCalls=%d (must fail closed)", got, err, autoCalls)
	}

	// Pinned interface gone or virtual (not a candidate at all): same.
	stubUplinkCandidates(t, []UplinkCandidate{{Name: "en0", Available: true}}, nil)
	if _, err := uplinkWith(t.Context(), dir, auto); !errors.Is(err, ErrUplinkUnavailable) || autoCalls != 0 {
		t.Fatalf("pinned and missing: %v autoCalls=%d", err, autoCalls)
	}

	// Candidate listing failure is reported, still no fallback.
	stubUplinkCandidates(t, nil, errors.New("boom"))
	if _, err := uplinkWith(t.Context(), dir, auto); err == nil || autoCalls != 0 {
		t.Fatalf("listing failure: %v autoCalls=%d", err, autoCalls)
	}
}

func TestCheckInterfaceBindingUsesPinnedUplink(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(config, []byte("interface-name: en1\nproxies:\n  - {name: a, type: ss, server: 203.0.113.9, port: 1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SetPreferredInterface(dir, "en1"); err != nil {
		t.Fatal(err)
	}
	stubUplinkCandidates(t, []UplinkCandidate{{Name: "en0", Available: true}, {Name: "en1", Available: true}}, nil)
	if err := CheckInterfaceBinding(t.Context(), config); err != nil {
		t.Fatalf("core bound to the pinned interface must pass: %v", err)
	}
	if err := SetPreferredInterface(dir, "en0"); err != nil {
		t.Fatal(err)
	}
	var stale *StaleInterfaceError
	if err := CheckInterfaceBinding(t.Context(), config); !errors.As(err, &stale) || stale.Bound != "en1" || stale.Current != "en0" {
		t.Fatalf("pin moved to en0: want stale binding, got %v", err)
	}
}

func TestBindInterfaceWritesPinnedName(t *testing.T) {
	out, err := BindInterface([]byte("proxies:\n  - {name: a, type: ss, server: 203.0.113.9, port: 1, interface-name: en0}\n"), "en1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	_ = os.WriteFile(path, out, 0600)
	if !BindingMatches(path, "en1") || BindingMatches(path, "en0") {
		t.Fatalf("runtime must be bound to en1 only:\n%s", out)
	}
}

func TestParseDarwinHardwarePorts(t *testing.T) {
	hardware := `
Hardware Port: Ethernet Adapter (en4)
Device: en4
Ethernet Address: 00:11:22:33:44:55

Hardware Port: Thunderbolt Bridge
Device: bridge0
Ethernet Address: 82:13:80:81:b0:01

Hardware Port: Wi-Fi
Device: en0
Ethernet Address: a4:83:e7:6e:ec:4a

Hardware Port: iPhone USB
Device: en7
Ethernet Address: 11:22:33:44:55:66

Hardware Port: Thunderbolt 1
Device: en1
Ethernet Address: 82:13:80:81:b0:01

VLAN Configurations
===================
`
	up := map[string]bool{"en0": true, "en7": true}
	ips := map[string]string{"en0": "192.168.100.114", "en7": "172.20.10.2"}
	got := parseDarwinHardwarePorts(hardware, func(n string) bool { return up[n] }, func(n string) string { return ips[n] })
	want := []UplinkCandidate{
		{Name: "en4", Label: "Ethernet Adapter (en4)"},
		{Name: "en0", Label: "Wi-Fi", IPv4: "192.168.100.114", Available: true},
		{Name: "en7", Label: "iPhone USB", IPv4: "172.20.10.2", Available: true},
		{Name: "en1", Label: "Thunderbolt 1"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("candidate %d: got %+v want %+v", i, got[i], want[i])
		}
	}
}

func TestUplinkCandidatesSortsUsableFirst(t *testing.T) {
	stubUplinkCandidates(t, []UplinkCandidate{{Name: "en5"}, {Name: "en1", Available: true}, {Name: "en0", Available: true}}, nil)
	list, err := UplinkCandidates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if list[0].Name != "en0" || list[1].Name != "en1" || list[2].Name != "en5" {
		t.Fatalf("order: %+v", list)
	}
}

func TestLegacyUplinkJSONCompatibility(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "uplink.json")
	// Exact format written by pre-merge fork versions on Windows/macOS/Linux.
	if err := os.WriteFile(path, []byte(`{"interface":"WLAN"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := PreferredInterface(dir); got != "WLAN" {
		t.Fatalf("legacy uplink.json: got %q, want %q", got, "WLAN")
	}
	// Trailing newline / whitespace must also be accepted.
	if err := os.WriteFile(path, []byte("{\n  \"interface\": \"以太网 2\"\n}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := PreferredInterface(dir); got != "以太网 2" {
		t.Fatalf("legacy formatted uplink.json: got %q, want %q", got, "以太网 2")
	}
	// Newly written file keeps the exact legacy JSON shape.
	if err := SetPreferredInterface(dir, "WLAN"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"interface":"WLAN"}` {
		t.Fatalf("written uplink.json = %q, want %q", string(raw), `{"interface":"WLAN"}`)
	}
}

func TestRankUplinksWithPin(t *testing.T) {
	candidates := []uplink{
		{Name: "utun4", Physical: false, IPv4: true, Routed: true, Metric: 0},
		{Name: "eth0", Physical: true, IPv4: true, Routed: true, Metric: 10, Order: 1},
		{Name: "eth1", Physical: true, IPv4: true, Routed: true, Metric: 50, Order: 2},
		{Name: "wlan-hotspot", Physical: true, IPv4: true, Routed: false, Order: 3}, // connected Wi-Fi without default route
		{Name: "wlan-down", Physical: true, IPv4: false, Routed: false, Order: 4},
	}

	// Unpinned: completely follows upstream rankUplinks (preserving multi-candidate fallback order).
	ranked, err := rankUplinksWithPin(candidates, "")
	if err != nil {
		t.Fatalf("unpinned err: %v", err)
	}
	if want := []string{"eth0", "eth1"}; !reflect.DeepEqual(ranked, want) {
		t.Fatalf("unpinned ranked %v, want %v", ranked, want)
	}

	// Pinned and available (even without holding the default route): returns ONLY that interface.
	ranked, err = rankUplinksWithPin(candidates, "wlan-hotspot")
	if err != nil {
		t.Fatalf("pinned unrouted Wi-Fi err: %v", err)
	}
	if want := []string{"wlan-hotspot"}; !reflect.DeepEqual(ranked, want) {
		t.Fatalf("pinned unrouted Wi-Fi ranked %v, want %v", ranked, want)
	}

	// Pinned and available with default route: returns ONLY that interface (no fallback to eth0).
	ranked, err = rankUplinksWithPin(candidates, "eth1")
	if err != nil {
		t.Fatalf("pinned eth1 err: %v", err)
	}
	if want := []string{"eth1"}; !reflect.DeepEqual(ranked, want) {
		t.Fatalf("pinned eth1 ranked %v, want %v", ranked, want)
	}

	// Pinned but down / missing / virtual: ErrUplinkUnavailable, never falls back to eth0.
	for _, unavailable := range []string{"wlan-down", "en9", "utun4"} {
		ranked, err = rankUplinksWithPin(candidates, unavailable)
		if !errors.Is(err, ErrUplinkUnavailable) || len(ranked) != 0 {
			t.Fatalf("pinned %q: got ranked=%v err=%v, want ErrUplinkUnavailable and no fallback", unavailable, ranked, err)
		}
	}
}

// Upstream #1145 (per-node Tailscale / directly attached private subnet routing)
// stays intact when the user pins a physical uplink: pinning replaces only the
// default physical uplink (top-level interface-name), not per-node Tailscale or
// private-subnet overrides.
func TestPinnedUplinkPreservesPerNodeHostRoutes1145(t *testing.T) {
	ifaces := []hostInterface{
		{name: "en0", prefixes: []netip.Prefix{netip.MustParsePrefix("192.168.100.114/24")}},
		{name: "en1", prefixes: []netip.Prefix{netip.MustParsePrefix("172.20.10.2/24")}},
		{name: "utun4", prefixes: []netip.Prefix{netip.MustParsePrefix("100.100.1.5/32")}},
		{name: "eth2", prefixes: []netip.Prefix{netip.MustParsePrefix("10.99.0.1/24")}},
		{name: "Meta", prefixes: []netip.Prefix{netip.MustParsePrefix("198.18.0.1/16")}},
	}
	mockHostNetworkWithDNS(t, ifaces, func(dst netip.Addr) (netip.Addr, bool) {
		switch {
		case tailscaleIPv4Prefix.Contains(dst):
			return netip.MustParseAddr("100.100.1.5"), true
		case netip.MustParsePrefix("10.99.0.0/24").Contains(dst):
			return netip.MustParseAddr("10.99.0.1"), true
		default:
			return netip.MustParseAddr("192.168.100.114"), true
		}
	}, func(host string, _, _ []string, _ bool) ([]netip.Addr, error) {
		switch host {
		case "pub.example.com":
			return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil
		case "ts.example.net":
			return []netip.Addr{netip.MustParseAddr("100.64.0.10")}, nil
		case "lan.internal":
			return []netip.Addr{netip.MustParseAddr("10.99.0.5")}, nil
		default:
			return nil, errDNSNotFound
		}
	})

	input := []byte(testDoHConfig + `proxies:
  - {name: pub, type: ss, server: pub.example.com, port: 443, interface-name: en0}
  - {name: ts-node, type: socks5, server: ts.example.net, port: 1080}
  - {name: lan-node, type: socks5, server: lan.internal, port: 1080}
  - {name: chained, type: ss, server: pub.example.com, port: 8443, dialer-proxy: ts-node}
`)
	bound, err := BindInterface(input, "en1")
	if err != nil {
		t.Fatal(err)
	}
	cfg, nodes := proxyMapByName(t, bound)
	if cfg["interface-name"] != "en1" {
		t.Fatalf("top-level interface-name = %v, want en1", cfg["interface-name"])
	}
	if nodes["pub"]["interface-name"] != "en1" {
		t.Fatalf("public node must follow pinned en1, got %v", nodes["pub"]["interface-name"])
	}
	if nodes["ts-node"]["interface-name"] != "utun4" {
		t.Fatalf("Tailscale domain node must keep #1145 per-node binding utun4, got %v", nodes["ts-node"]["interface-name"])
	}
	if nodes["lan-node"]["interface-name"] != "eth2" {
		t.Fatalf("private LAN domain node must keep #1145 per-node binding eth2, got %v", nodes["lan-node"]["interface-name"])
	}
	if _, hasOverride := nodes["chained"]["interface-name"]; hasOverride {
		t.Fatalf("chained hop must not get a host interface override, got %v", nodes["chained"]["interface-name"])
	}

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, bound, 0600); err != nil {
		t.Fatal(err)
	}
	if err := SetPreferredInterface(dir, "en1"); err != nil {
		t.Fatal(err)
	}
	stubUplinkCandidates(t, []UplinkCandidate{
		{Name: "en0", Available: true},
		{Name: "en1", Available: true},
	}, nil)
	if err := CheckInterfaceBinding(t.Context(), configPath); err != nil {
		t.Fatalf("binding with pinned en1 + #1145 overrides must pass: %v", err)
	}

	// Dropping the pinned interface must fail closed even though en0 and utun4 are up.
	stubUplinkCandidates(t, []UplinkCandidate{
		{Name: "en0", Available: true},
		{Name: "en1", Available: false},
	}, nil)
	if err := CheckInterfaceBinding(t.Context(), configPath); !errors.Is(err, ErrUplinkUnavailable) {
		t.Fatalf("dropped pinned en1 must report ErrUplinkUnavailable, got %v", err)
	}
}

func TestWindowsUplinkCandidatesPure(t *testing.T) {
	bridgedMAC := []byte{0x00, 0x1b, 0x21, 0xaa, 0xbb, 0xcc}
	list := []windowsAdapterInfo{
		{index: 3, name: "以太网", description: "Realtek PCIe GbE Family Controller", metric: 25, hardware: true, ipv4: true, mac: []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60}},
		{index: 12, name: "WLAN", description: "Intel Wi-Fi 6 AX201", metric: 50, hardware: true, ipv4: true, mac: []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x61}},
		{index: 18, name: "Ethernet Bridged", description: "Intel I219-V", hardware: true, ipv4: false, mac: bridgedMAC},
		{index: 19, name: "vEthernet (External)", description: "Hyper-V Virtual Ethernet Adapter", metric: 35, hardware: false, ipv4: true, mac: bridgedMAC},
		{index: 20, name: "vEthernet (Default Switch)", description: "Hyper-V Virtual Ethernet Adapter #2", metric: 5000, hardware: false, ipv4: true, mac: []byte{0x00, 0x15, 0x5d, 0x00, 0x01, 0x02}},
		{index: 21, name: "Tailscale", description: "Tailscale Tunnel", metric: 5, hardware: false, ipv4: true},
		{index: 22, name: "Meta", description: "Meta Tunnel", metric: 0, hardware: false, ipv4: true},
		{index: 23, name: "bad/name", description: "Invalid", hardware: true, ipv4: true, mac: []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x62}},
	}
	ips := map[string]string{
		"以太网":                  "192.168.100.10",
		"WLAN":                 "172.20.10.2",
		"vEthernet (External)": "192.168.50.10",
	}
	adapters := windowsUplinkAdapters(list)
	got := windowsUplinkCandidatesFromAdapters(adapters, func(name string) string { return ips[name] })
	want := []UplinkCandidate{
		{Name: "以太网", IPv4: "192.168.100.10", Available: true},
		{Name: "WLAN", IPv4: "172.20.10.2", Available: true},
		{Name: "vEthernet (External)", IPv4: "192.168.50.10", Available: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("windows candidates = %+v, want %+v", got, want)
	}

	// Pinning WLAN succeeds even without a default route; virtual adapters fail closed.
	uplinks := uplinksFromCandidates(got)
	if ranked, err := rankUplinksWithPin(uplinks, "WLAN"); err != nil || !reflect.DeepEqual(ranked, []string{"WLAN"}) {
		t.Fatalf("pin WLAN: ranked=%v err=%v", ranked, err)
	}
	for _, disallowed := range []string{"Tailscale", "Meta", "vEthernet (Default Switch)", "bad/name"} {
		if ranked, err := rankUplinksWithPin(uplinks, disallowed); !errors.Is(err, ErrUplinkUnavailable) || len(ranked) != 0 {
			t.Fatalf("pin %q: ranked=%v err=%v, want ErrUplinkUnavailable", disallowed, ranked, err)
		}
	}
}
