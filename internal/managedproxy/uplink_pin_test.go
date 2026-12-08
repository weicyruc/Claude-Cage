package managedproxy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	dir := t.TempDir()
	if got := PreferredInterface(dir); got != "" {
		t.Fatalf("no file: got %q, want automatic", got)
	}
	if err := SetPreferredInterface(dir, "en1"); err != nil {
		t.Fatal(err)
	}
	if got := PreferredInterface(dir); got != "en1" {
		t.Fatalf("got %q, want en1", got)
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
