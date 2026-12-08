package managedproxy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"
)

// Uplink pinning on top of upstream's unified uplink ranking (uplink.go).
//
// By default (no pin in uplink.json) the core binds to the host's preferred
// physical uplink chosen by rankUplinks (PhysicalInterface: physical, IPv4,
// default-routed, ordered by route cost). A user can pin one physical
// interface instead, for example Wi-Fi to a phone hotspot while the wired port
// leads to a soft router whose own proxy rules would otherwise re-route (or
// silently re-proxy) every connection of the core.
//
// A pinned interface never falls back. When it is down, has no IPv4 address
// or is no longer a physical port, the core is not (re)bound and Cage's
// network stays closed until the interface returns or the user changes the
// choice. Only the user can switch back to automatic selection.
//
// Interaction with per-node host routing (#1145 / route_interface.go):
// Pinning replaces ONLY the choice of the default physical uplink (top-level
// interface-name in the core config). Upstream's per-node interface-name
// binding for direct proxy nodes whose server (literal IP or DoH-resolved
// domain) routes via Tailscale or a directly attached private subnet keeps
// its upstream behavior unchanged.

const uplinkFile = "uplink.json"

type uplinkPreference struct {
	Interface string `json:"interface"`
}

// UplinkCandidate is a host interface the user may pin the core to.
type UplinkCandidate struct {
	Name      string `json:"name"`            // OS interface name (en0, WLAN, wlp3s0…)
	Label     string `json:"label,omitempty"` // hardware port / adapter label shown to the user
	IPv4      string `json:"ipv4,omitempty"`
	Available bool   `json:"available"` // up, carrier, routable IPv4
}

// ErrUplinkUnavailable reports that the pinned interface cannot be used now.
var ErrUplinkUnavailable = errors.New("pinned uplink interface unavailable")

type uplinkUnavailableError struct{ name string }

func (e uplinkUnavailableError) Error() string {
	return "指定的出口网卡当前不可用（未连接、没有 IPv4 地址或不是物理网卡）；Cage 外网保持关闭，不会改用其他网卡。请连接该网卡，或在代理设置中改选出口网卡"
}
func (uplinkUnavailableError) Is(target error) bool { return target == ErrUplinkUnavailable }

func validInterfaceName(name string) bool {
	if name == "" || len(name) > 256 || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// PreferredInterface returns the pinned interface stored in proxyDir, or ""
// for automatic selection (also for a missing or unreadable file).
func PreferredInterface(proxyDir string) string {
	data, err := os.ReadFile(filepath.Join(proxyDir, uplinkFile))
	if err != nil || len(data) > 4096 {
		return ""
	}
	var p uplinkPreference
	if json.Unmarshal(data, &p) != nil || !validInterfaceName(p.Interface) {
		return ""
	}
	return p.Interface
}

// SetPreferredInterface pins name ("" restores automatic selection). The
// caller rebinds the core afterwards; this only records the choice.
func SetPreferredInterface(proxyDir, name string) error {
	path := filepath.Join(proxyDir, uplinkFile)
	if name == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if !validInterfaceName(name) {
		return errors.New("网卡名称无效")
	}
	data, _ := json.Marshal(uplinkPreference{Interface: name})
	return Write(path, data)
}

// rankUplinksWithPin applies an optional user pin on top of upstream's unified
// rankUplinks ordering:
//   - pinned == "": returns rankUplinks(candidates) unchanged (all physical,
//     IPv4-capable, default-routed uplinks ordered by route cost, preserving
//     upstream's multi-candidate fallback order).
//   - pinned != "": accepts the pinned interface iff candidates contains a
//     physical, IPv4-capable entry with that exact name. Routed is intentionally
//     NOT required so a connected secondary physical interface (e.g. Wi-Fi to a
//     hotspot while wired Ethernet holds the default route) can be pinned.
//     Returns []string{pinned} alone when usable, or ErrUplinkUnavailable with
//     no fallback when unavailable or virtual.
func rankUplinksWithPin(candidates []uplink, pinned string) ([]string, error) {
	if pinned == "" {
		return rankUplinks(candidates), nil
	}
	for _, c := range candidates {
		if c.Name == pinned && c.Physical && c.IPv4 {
			return []string{pinned}, nil
		}
	}
	return nil, uplinkUnavailableError{pinned}
}

func uplinksFromCandidates(list []UplinkCandidate) []uplink {
	facts := make([]uplink, 0, len(list))
	for _, c := range list {
		facts = append(facts, uplink{
			Name:     c.Name,
			Physical: true,
			IPv4:     c.Available,
		})
	}
	return facts
}

// UplinkInterface is the interface the core must bind to for the profile
// whose proxy directory is proxyDir: the pinned one when usable, otherwise an
// error (never a fallback); the automatic choice when nothing is pinned.
func UplinkInterface(ctx context.Context, proxyDir string) (string, error) {
	return uplinkWith(ctx, proxyDir, PhysicalInterface)
}

func uplinkWith(ctx context.Context, proxyDir string, auto func(context.Context) (string, error)) (string, error) {
	pinned := PreferredInterface(proxyDir)
	if pinned == "" {
		return auto(ctx)
	}
	return PinnedInterface(ctx, pinned)
}

// PinnedInterface checks that name is a physical uplink candidate that is
// usable right now and returns it.
func PinnedInterface(ctx context.Context, name string) (string, error) {
	list, err := uplinkCandidates(ctx)
	if err != nil {
		return "", err
	}
	ranked, err := rankUplinksWithPin(uplinksFromCandidates(list), name)
	if err != nil {
		return "", err
	}
	return ranked[0], nil
}

// UplinkCandidates lists the host's physical interfaces (available or not)
// with their labels, sorted with usable ones first.
func UplinkCandidates(ctx context.Context) ([]UplinkCandidate, error) {
	list, err := uplinkCandidates(ctx)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Available != list[j].Available {
			return list[i].Available
		}
		return list[i].Name < list[j].Name
	})
	return list, nil
}

var uplinkCandidates = func(ctx context.Context) ([]UplinkCandidate, error) {
	switch runtime.GOOS {
	case "darwin":
		return darwinUplinkCandidates(ctx)
	case "linux":
		return linuxUplinkCandidates(ctx)
	case "windows":
		return windowsUplinkCandidates(ctx)
	}
	return nil, errors.New("当前系统不支持选择出口网卡")
}

func interfaceIPv4(name string) string {
	interfaces, err := listNetInterfaces()
	if err != nil {
		return ""
	}
	for _, iface := range interfaces {
		if iface.Name != name {
			continue
		}
		addresses, _ := netInterfaceAddrs(iface)
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err == nil && ip.To4() != nil && !ip.IsLinkLocalUnicast() && !ip.IsLoopback() && !ip.IsUnspecified() {
				return ip.String()
			}
		}
	}
	return ""
}

// macOS: hardware ports from networksetup (Wi-Fi, Ethernet, USB/Thunderbolt
// adapters, iPhone USB), never utun/bridge/VM links.
func darwinUplinkCandidates(ctx context.Context) ([]UplinkCandidate, error) {
	hardware, err := runDarwinNetworksetup(ctx)
	if err != nil {
		return nil, errors.New("无法读取物理网卡，请检查主机网络后重试")
	}
	return parseDarwinHardwarePorts(string(hardware), InterfaceAvailable, interfaceIPv4), nil
}

func parseDarwinHardwarePorts(hardware string, available func(string) bool, ipv4 func(string) string) []UplinkCandidate {
	var out []UplinkCandidate
	seen := map[string]bool{}
	port := ""
	for _, line := range strings.Split(hardware, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Hardware Port:"); ok {
			port = strings.TrimSpace(v)
			continue
		}
		v, ok := strings.CutPrefix(line, "Device:")
		if !ok {
			continue
		}
		name := strings.TrimSpace(v)
		if name == "" || seen[name] || isVirtualMACInterface(name) || strings.EqualFold(port, "Thunderbolt Bridge") || !validInterfaceName(name) {
			continue
		}
		seen[name] = true
		out = append(out, UplinkCandidate{Name: name, Label: port, IPv4: ipv4(name), Available: available(name)})
	}
	return out
}

// windowsUplinkCandidatesFromAdapters converts the Up physical/Hyper-V-twin
// adapters accepted by windowsUplinkAdapters into UplinkCandidates. Kept
// platform-independent so Windows candidate selection can be tested on any OS.
func windowsUplinkCandidatesFromAdapters(adapters map[uint32]windowsPhysicalAdapter, ipv4 func(string) string) []UplinkCandidate {
	indices := make([]uint32, 0, len(adapters))
	for index := range adapters {
		indices = append(indices, index)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	out := make([]UplinkCandidate, 0, len(indices))
	for _, index := range indices {
		a := adapters[index]
		if !validInterfaceName(a.name) {
			continue
		}
		out = append(out, UplinkCandidate{Name: a.name, IPv4: ipv4(a.name), Available: true})
	}
	return out
}
