package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/managedproxy"
)

func stubUplink(t *testing.T, auto string, pinned func(context.Context, string) (string, error)) {
	t.Helper()
	prevAuto, prevPinned := physicalProxyInterface, proxyPinnedInterface
	t.Cleanup(func() { physicalProxyInterface, proxyPinnedInterface = prevAuto, prevPinned })
	physicalProxyInterface = func(context.Context) (string, error) { return auto, nil }
	proxyPinnedInterface = pinned
}

// The wired uplink (en0, a soft router) stays the system default, but the
// user pinned Wi-Fi (en1). When Wi-Fi drops, the network must close instead
// of quietly binding the core back to the soft router.
func TestPinnedUplinkDownClosesGateWithoutDefaultFallback(t *testing.T) {
	s, gate := interfaceMonitorServer(t)
	grantTestGate(t, gate)
	destination := netip.MustParseAddrPort("8.8.8.8:443")
	if !gate.Allows("tcp", destination) {
		t.Fatal("fixture did not grant egress")
	}
	if err := managedproxy.SetPreferredInterface(managedproxy.Dir(s.profile), "en1"); err != nil {
		t.Fatal(err)
	}
	defaultUsed := false
	prevAuto, prevPinned := physicalProxyInterface, proxyPinnedInterface
	t.Cleanup(func() { physicalProxyInterface, proxyPinnedInterface = prevAuto, prevPinned })
	physicalProxyInterface = func(context.Context) (string, error) { defaultUsed = true; return "en0", nil }
	const down = "pinned Wi-Fi is down"
	proxyPinnedInterface = func(_ context.Context, name string) (string, error) {
		if name != "en1" {
			t.Errorf("checked %q, want the pinned en1", name)
		}
		return "", errors.Join(managedproxy.ErrUplinkUnavailable, errors.New(down))
	}
	observed := s.observeProxyInterface(context.Background())
	s.op.Lock()
	s.applyProxyInterfaceObservation(observed)
	s.op.Unlock()
	after := gate.Status()
	if defaultUsed {
		t.Fatal("the default (soft router) uplink was consulted although an interface is pinned")
	}
	if after.Mode != cage.GateClosed || !strings.Contains(after.Reason, down) || gate.Allows("tcp", destination) || !s.proxyNetworkLost {
		t.Fatalf("pinned uplink down did not close the network: %+v", after)
	}
	if s.jobs.snapshot().Running {
		t.Fatal("a rebind was started onto another interface")
	}
	data, _ := os.ReadFile(filepath.Join(s.profile, "proxy", "config.yaml"))
	if !strings.Contains(string(data), "interface-name: en0") {
		t.Fatal("runtime config was rewritten")
	}
}

// Pinning another interface while the core runs on the default one is seen as
// a stale binding: the gate closes and a rebind is queued.
func TestPinnedUplinkDifferentFromBoundTriggersRebind(t *testing.T) {
	s, gate := interfaceMonitorServer(t)
	grantTestGate(t, gate)
	if err := managedproxy.SetPreferredInterface(managedproxy.Dir(s.profile), "en1"); err != nil {
		t.Fatal(err)
	}
	stubUplink(t, "en0", func(_ context.Context, name string) (string, error) { return name, nil })
	if name, err := s.proxyUplink(context.Background()); err != nil || name != "en1" {
		t.Fatalf("proxyUplink = %q, %v; want the pinned en1", name, err)
	}
	observed := s.observeProxyInterface(context.Background())
	if observed.name != "en1" || observed.bound != "en0" || observed.bindingMatches {
		t.Fatalf("observation %+v", observed)
	}
	s.op.Lock()
	s.applyProxyInterfaceObservation(observed)
	queued := s.jobs.snapshot().Kind == "proxy-network" && s.jobs.snapshot().Running
	closed := gate.Status().Mode == cage.GateClosed
	finished := make(chan struct{})
	s.launch(httptest.NewRecorder(), "stop", func() error { close(finished); return nil })
	s.op.Unlock()
	<-finished
	s.op.Lock()
	s.op.Unlock()
	if !queued || !closed {
		t.Fatalf("queued=%v closed=%v", queued, closed)
	}
}

func TestProxyInterfacesAPI(t *testing.T) {
	s := testServer(t)
	prevList := proxyUplinkCandidates
	t.Cleanup(func() { proxyUplinkCandidates = prevList })
	proxyUplinkCandidates = func(context.Context) ([]managedproxy.UplinkCandidate, error) {
		return []managedproxy.UplinkCandidate{{Name: "en1", Label: "Wi-Fi", IPv4: "172.20.10.2", Available: true}, {Name: "en0", Label: "Ethernet", IPv4: "192.168.100.114", Available: true}}, nil
	}
	stubUplink(t, "en0", func(_ context.Context, name string) (string, error) {
		if name == "en1" || name == "en0" {
			return name, nil
		}
		return "", errors.Join(managedproxy.ErrUplinkUnavailable, errors.New("down"))
	})
	get := func() map[string]any {
		w := httptest.NewRecorder()
		s.proxyInterfaces(w, httptest.NewRequest("GET", "/api/proxy/interfaces", nil))
		var v map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return v
	}
	v := get()
	if v["preferred"] != "" || v["auto"] != "en0" || len(v["candidates"].([]any)) != 2 {
		t.Fatalf("initial %+v", v)
	}

	// An unavailable interface is refused before any job runs.
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/proxy/interface", strings.NewReader(`{"name":"en9"}`))
	req.Header.Set("Content-Type", "application/json")
	s.proxySetInterface(w, req)
	if w.Code != http.StatusConflict || managedproxy.PreferredInterface(managedproxy.Dir(s.profile)) != "" {
		t.Fatalf("unavailable pin: %d %s", w.Code, w.Body)
	}

	// The choice is recorded first; the fixture has no bundled core, so the
	// immediate rebind of the applied proxy may fail here.
	_ = s.changeProxyUplink("en1")
	if got := managedproxy.PreferredInterface(managedproxy.Dir(s.profile)); got != "en1" {
		t.Fatalf("preference %q", got)
	}
	if v = get(); v["preferred"] != "en1" {
		t.Fatalf("after pin %+v", v)
	}

	// A pinned interface that disappeared is still listed so the user sees it.
	proxyUplinkCandidates = func(context.Context) ([]managedproxy.UplinkCandidate, error) {
		return []managedproxy.UplinkCandidate{{Name: "en0", Available: true}}, nil
	}
	v = get()
	list := v["candidates"].([]any)
	last := list[len(list)-1].(map[string]any)
	if last["name"] != "en1" || last["available"] != false {
		t.Fatalf("missing pinned interface not listed: %+v", list)
	}

	_ = s.changeProxyUplink("")
	if got := managedproxy.PreferredInterface(managedproxy.Dir(s.profile)); got != "" {
		t.Fatalf("automatic not restored: %q", got)
	}
}
