package managedproxy

import (
	"context"
	"fmt"
	"time"
)

// Windows: the adapters automatic selection would accept (hardware adapters
// with IPv4, or the Hyper-V vEthernet twin of a bridged one). Only Up adapters
// are reported by IP Helper, so every listed adapter is available.
func windowsUplinkCandidates(ctx context.Context) ([]UplinkCandidate, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	adapters, err := windowsPhysicalAdapters(ctx)
	if err != nil {
		return nil, fmt.Errorf("无法读取 Windows 物理网卡信息: %w", err)
	}
	out := make([]UplinkCandidate, 0, len(adapters))
	for _, a := range adapters {
		if !validInterfaceName(a.name) {
			continue
		}
		out = append(out, UplinkCandidate{Name: a.name, IPv4: interfaceIPv4(a.name), Available: true})
	}
	return out, nil
}
