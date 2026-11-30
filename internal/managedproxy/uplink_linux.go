package managedproxy

import (
	"context"
	"net"
	"os"
	"path/filepath"
)

// Linux: interfaces that trace back to a PCI/USB/virtio device (the same rule
// as automatic selection), so docker/veth/tun/wireguard links never qualify.
func linuxUplinkCandidates(ctx context.Context) ([]UplinkCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	interfaces, err := listNetInterfaces()
	if err != nil {
		return nil, err
	}
	var out []UplinkCandidate
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 || !validInterfaceName(iface.Name) || !isPhysicalLink("/sys/class/net", iface.Name) {
			continue
		}
		label := ""
		if _, err := os.Stat(filepath.Join("/sys/class/net", iface.Name, "wireless")); err == nil {
			label = "Wi-Fi"
		}
		out = append(out, UplinkCandidate{Name: iface.Name, Label: label, IPv4: interfaceIPv4(iface.Name), Available: InterfaceAvailable(iface.Name)})
	}
	return out, nil
}
