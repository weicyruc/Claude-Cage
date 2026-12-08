package workbench

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
	"github.com/Lee-xeo/Claude-Cage/internal/managedproxy"
)

var proxyUplinkCandidates = managedproxy.UplinkCandidates
var setProxyPreferredInterface = managedproxy.SetPreferredInterface

// GET /api/proxy/interfaces: the physical interfaces the core can be pinned
// to, the pinned one ("" = automatic), the automatic choice and the interface
// the running core is bound to.
func (s *Server) proxyInterfaces(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	dir := managedproxy.Dir(s.profile)
	reply := map[string]any{"preferred": proxyPreferredInterface(dir), "candidates": []managedproxy.UplinkCandidate{}}
	list, err := proxyUplinkCandidates(ctx)
	if err != nil {
		reply["error"] = err.Error()
		list = nil
	}
	pinned := reply["preferred"].(string)
	if pinned != "" {
		found := false
		for _, c := range list {
			found = found || c.Name == pinned
		}
		if !found {
			// Still show the choice when the adapter is unplugged or gone.
			list = append(list, managedproxy.UplinkCandidate{Name: pinned})
		}
	}
	if list != nil {
		reply["candidates"] = list
	}
	if auto, err := physicalProxyInterface(ctx); err == nil {
		reply["auto"] = auto
	} else {
		reply["auto_error"] = err.Error()
	}
	if bound, err := managedproxy.BoundInterface(filepath.Join(dir, "config.yaml")); err == nil {
		reply["bound"] = bound
	}
	jsonReply(w, reply)
}

// POST /api/proxy/interface {"name": "en1"} pins the core to one physical
// interface; {"name": ""} returns to automatic selection. An applied proxy is
// rebound at once (the network gate closes until the exit check passes on the
// new interface).
func (s *Server) proxySetInterface(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &input, 4096) {
		return
	}
	name := strings.TrimSpace(input.Name)
	if name != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		_, err := proxyPinnedInterface(ctx, name)
		cancel()
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	s.launchRequest(w, r, "proxy", func() error { return s.changeProxyUplink(name) })
}

func (s *Server) changeProxyUplink(name string) error {
	dir := managedproxy.Dir(s.profile)
	if proxyPreferredInterface(dir) == name {
		return nil
	}
	if err := setProxyPreferredInterface(dir, name); err != nil {
		return err
	}
	label := name
	if label == "" {
		label = "自动（系统默认物理网卡）"
	}
	diagnostics.Log("info", "proxy", "出口网卡已改为 "+label)
	cfg, err := loadConfig(s.configPath)
	if err != nil {
		return err
	}
	if _, err := managedproxy.Applied(s.profile, cfg.ProxyURL, cfg.ProxyRevision); err != nil {
		// Not applied yet: the next start binds to the new choice.
		return nil
	}
	s.invalidateProxyBindingCheck()
	if err := s.closeProxyGate("出口网卡已更改，正在重新绑定代理并检查出口"); err != nil && !errors.Is(err, context.Canceled) {
		diagnostics.Log("warn", "proxy", "关闭外网放行失败："+err.Error())
	}
	return s.rebindProxyInterface()
}
