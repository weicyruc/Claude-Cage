import React, { useEffect, useRef, useState } from "react";
import { InlineSelect } from "./inline-select";
import { api } from "./api";
import { useTranslation } from "./interface-language.mjs";
import { useWindowVisibility } from "./window-visibility";

// Exit interface of the bundled core: automatic (the host's default physical
// uplink) or one pinned physical interface, e.g. Wi-Fi to a hotspot when the
// wired uplink is a soft router that would re-proxy the core's connections.
// A pinned interface never falls back; while it is unavailable Cage stays
// offline.
export function ProxyUplinkField({ busy, vmRunning, onConfirm, onChanged, onError }) {
  const tr = useTranslation();
  const windowVisible = useWindowVisibility();
  const [info, setInfo] = useState(null);
  const [saving, setSaving] = useState(false);
  const alive = useRef(true);
  const load = async () => {
    try {
      const value = await api("/proxy/interfaces");
      if (alive.current) setInfo(value);
    } catch (e) {
      if (alive.current) onError?.(e.message);
    }
  };
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, []);
  useEffect(() => {
    if (!windowVisible) return;
    load();
    const timer = setInterval(load, 10000);
    return () => clearInterval(timer);
  }, [windowVisible]);
  if (!info) return null;
  const change = async (name) => {
    if (name === info.preferred || saving) return;
    if (
      vmRunning &&
      !(await onConfirm({
        title: tr("切换出口网卡？"),
        body: tr("代理会重新绑定到新网卡并重新检查出口，期间网络短暂断开。"),
        confirm: tr("切换"),
      }))
    )
      return;
    setSaving(true);
    try {
      const job = await api("/proxy/interface", { name });
      let current;
      do {
        await new Promise((resolve) => setTimeout(resolve, 500));
        current = (await api("/status")).job;
      } while (current?.id === job.id && current.running);
      if (current?.id === job.id && current.error) throw new Error(current.error);
      await load();
      await onChanged?.();
    } catch (e) {
      onError?.(e.message);
      await load();
    } finally {
      if (alive.current) setSaving(false);
    }
  };
  const candidates = info.candidates || [];
  const describe = (c) =>
    [c.label ? `${c.label} (${c.name})` : c.name, c.ipv4 || "", c.available ? "" : tr("未连接")].filter(Boolean).join(" · ");
  const auto = info.auto ? tr("自动（当前：{0}）", info.auto) : tr("自动（系统默认物理网卡）");
  return (
    <label>
      {tr("出口网卡")}
      <InlineSelect
        aria-label={tr("出口网卡")}
        value={info.preferred || ""}
        disabled={busy || saving}
        onValueChange={change}
      >
        <option value="">{auto}</option>
        {candidates.map((c) => (
          <option key={c.name} value={c.name} disabled={!c.available && c.name !== info.preferred}>
            {describe(c)}
          </option>
        ))}
      </InlineSelect>
      <span className="field-help">
        {tr("上游是软路由等会改写代理流量的网络时，可指定 Wi-Fi 等其他网卡作为代理出口。指定的网卡不可用时 Cage 保持断网，不会改用其他网卡。")}
      </span>
    </label>
  );
}
