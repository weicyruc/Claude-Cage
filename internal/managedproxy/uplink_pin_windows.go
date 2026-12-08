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
	return windowsUplinkCandidatesFromAdapters(adapters, interfaceIPv4), nil
}
