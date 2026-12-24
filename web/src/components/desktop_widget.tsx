import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  API_BASE,
  buildWidgetMenuBarTitle,
  buildWidgetMetricItems,
  defaultDesktopWidgetSettings,
  fetchWithTimeout,
  WIDGET_METRIC_OPTIONS,
} from '../lib';
import type { DesktopWidgetSettings, WidgetMetricKey, WidgetSnapshot } from '../types';
import { Badge, Switch } from './ui';

type WebKitBridgeWindow = Window & {
  webkit?: {
    messageHandlers?: {
      lpgWidget?: {
        postMessage: (payload: Record<string, unknown>) => void;
      };
    };
  };
};

/** 向 macOS 原生悬浮面板发送消息（尺寸自适应、唤起设置、隐藏）；在普通浏览器中安全忽略。 */
function postNativeWidgetMessage(payload: Record<string, unknown>): boolean {
  const handler = (window as WebKitBridgeWindow).webkit?.messageHandlers?.lpgWidget;
  if (!handler) return false;
  handler.postMessage(payload);
  return true;
}

/**
 * DesktopWidgetView 是挂载在 /widget 路径的纯数据 Mini 悬浮条页面。
 * 它不加载管理控制台状态，仅订阅 /__widget/stream 的内存态实时事件。
 */
export function DesktopWidgetView() {
  const [snapshot, setSnapshot] = useState<WidgetSnapshot>({
    settings: defaultDesktopWidgetSettings,
    desktopAvailable: false,
    inFlight: 0,
    updatedAt: '',
  });
  const [connected, setConnected] = useState(false);
  const [pulse, setPulse] = useState(false);
  const [autoFolded, setAutoFolded] = useState(false);
  const [hovered, setHovered] = useState(false);
  const pillRef = useRef<HTMLDivElement | null>(null);
  const lastSeqRef = useRef<number>(0);

  useEffect(() => {
    document.documentElement.classList.add('lpg-widget-mode');
    document.title = 'LLM Protocol Gateway · Mini 悬浮条';
    return () => {
      document.documentElement.classList.remove('lpg-widget-mode');
    };
  }, []);

  useEffect(() => {
    let closed = false;
    let source: EventSource | null = null;
    let reconnectTimer: number | null = null;

    const loadSnapshot = async () => {
      try {
        const res = await fetchWithTimeout(`${API_BASE}/__widget/snapshot`, { cache: 'no-store' }, 4000);
        if (!res.ok || closed) return;
        const data = (await res.json()) as WidgetSnapshot;
        if (!closed) setSnapshot(data);
      } catch {
        // 忽略瞬时重试错误，SSE 重连后会自动补齐。
      }
    };

    const connect = () => {
      if (closed) return;
      source = new EventSource(`${API_BASE}/__widget/stream`);
      const applyFrame = (event: MessageEvent<string>) => {
        try {
          const data = JSON.parse(event.data) as WidgetSnapshot;
          if (!closed) {
            setSnapshot(data);
            setConnected(true);
          }
        } catch {
          // 忽略格式异常帧。
        }
      };
      source.addEventListener('snapshot', applyFrame as EventListener);
      source.addEventListener('state', applyFrame as EventListener);
      source.onopen = () => {
        if (!closed) setConnected(true);
      };
      source.onerror = () => {
        if (closed) return;
        setConnected(false);
        source?.close();
        source = null;
        if (reconnectTimer != null) window.clearTimeout(reconnectTimer);
        reconnectTimer = window.setTimeout(connect, 2000);
      };
    };

    void loadSnapshot();
    connect();
    return () => {
      closed = true;
      if (reconnectTimer != null) window.clearTimeout(reconnectTimer);
      source?.close();
    };
  }, []);

  const settings = snapshot.settings || defaultDesktopWidgetSettings;
  const menuBarMode = settings.dockMode === 'menu_bar';
  const call = snapshot.lastCall;
  const seq = call?.seq || 0;

  // 每次新调用结束触发一次轻脉冲提示，并在 auto_hide 模式下重新开始保留倒计时。
  useEffect(() => {
    if (seq > 0 && seq !== lastSeqRef.current) {
      lastSeqRef.current = seq;
      setPulse(true);
      setAutoFolded(false);
      const t = window.setTimeout(() => setPulse(false), 900);
      return () => window.clearTimeout(t);
    }
    return undefined;
  }, [seq]);

  useEffect(() => {
    if (menuBarMode || snapshot.inFlight > 0) {
      setAutoFolded(false);
      return undefined;
    }
    if (settings.idleBehavior !== 'auto_hide' || !call) {
      setAutoFolded(false);
      return undefined;
    }
    const holdMs = Math.max(1000, (settings.holdSeconds || 15) * 1000);
    const timer = window.setTimeout(() => setAutoFolded(true), holdMs);
    return () => window.clearTimeout(timer);
  }, [menuBarMode, snapshot.inFlight, settings.idleBehavior, settings.holdSeconds, seq, call]);

  const metricItems = useMemo(
    () => buildWidgetMetricItems(settings.metrics, call, snapshot.inFlight),
    [settings.metrics, call, snapshot.inFlight],
  );
  const menuBarTitle = useMemo(
    () => buildWidgetMenuBarTitle(settings.metrics, call, snapshot.inFlight, connected),
    [settings.metrics, call, snapshot.inFlight, connected],
  );

  // 菜单栏模式：把紧凑指标标题推给原生 NSStatusItem，菜单栏本体始终由系统绘制。
  useEffect(() => {
    if (!menuBarMode || !settings.enabled) return;
    postNativeWidgetMessage({
      type: 'menuBarUpdate',
      text: menuBarTitle.text,
      tooltip: menuBarTitle.tooltip,
      tone: menuBarTitle.tone,
    });
  }, [menuBarMode, settings.enabled, menuBarTitle.text, menuBarTitle.tooltip, menuBarTitle.tone]);

  // 让原生 NSPanel 紧密贴合胶囊实际渲染尺寸，不留多余透明遮挡区域。
  useEffect(() => {
    if (menuBarMode) return undefined;
    const el = pillRef.current;
    if (!el) return undefined;
    const syncSize = () => {
      const rect = el.getBoundingClientRect();
      postNativeWidgetMessage({
        type: 'resize',
        width: Math.ceil(rect.width) + 24,
        height: Math.ceil(rect.height) + 18,
      });
    };
    syncSize();
    const ro = new ResizeObserver(syncSize);
    ro.observe(el);
    return () => ro.disconnect();
  }, [menuBarMode, metricItems, autoFolded, hovered, snapshot.inFlight, connected, call?.status]);

  const alpha = Math.max(0.55, Math.min(1, (settings.opacity || 92) / 100));
  const isError = !!call && call.status >= 400 && call.status !== 499;
  const isCanceled = !!call && call.status === 499;
  const dotKind = !connected
    ? 'offline'
    : snapshot.inFlight > 0
      ? 'running'
      : isError
        ? 'error'
        : isCanceled
          ? 'idle'
          : call
            ? 'ok'
            : 'idle';

  const openSettings = () => {
    if (!postNativeWidgetMessage({ type: 'openWidgetSettings' })) {
      void fetch(`${API_BASE}/__widget/open-console`, { method: 'POST' }).catch(() => {});
    }
  };

  const hideWidget = () => {
    if (!postNativeWidgetMessage({ type: 'hideWidget' })) {
      void fetch(`${API_BASE}/__settings/desktop-widget`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ enabled: false }),
      }).catch(() => {});
    }
  };

  const folded = !menuBarMode && autoFolded && !hovered && snapshot.inFlight === 0;

  return (
    <div className="lpg-widget-stage">
      <div
        ref={pillRef}
        className={`lpg-widget-pill${pulse ? ' is-pulse' : ''}${folded ? ' is-folded' : ''}`}
        style={{ backgroundColor: `rgba(15, 23, 42, ${folded ? Math.min(0.68, alpha) : alpha})` }}
        onMouseEnter={() => setHovered(true)}
        onMouseLeave={() => setHovered(false)}
        title={call ? `${call.model} · ${call.providerName || call.providerId} · HTTP ${call.status}` : 'LLM Protocol Gateway'}
      >
        <span className={`lpg-widget-dot ${dotKind}`} />

        {folded ? (
          <span className="lpg-widget-folded-label">GW</span>
        ) : (
          <>
            {snapshot.inFlight > 0 ? (
              <span className="lpg-widget-live-chip">
                {snapshot.inFlight > 1 ? `${snapshot.inFlight} 路推理` : '推理中'}
              </span>
            ) : null}

            {isError && snapshot.inFlight === 0 ? (
              <span className="lpg-widget-status-bad">HTTP {call?.status}</span>
            ) : isCanceled && snapshot.inFlight === 0 ? (
              <span className="lpg-widget-status-muted">已取消</span>
            ) : null}

            <div className="lpg-widget-metrics">
              {metricItems.map((item) => (
                <div className="lpg-widget-metric" key={item.key} title={item.title}>
                  <span className="lpg-widget-metric-label">{item.label}</span>
                  <span className={`lpg-widget-metric-value${item.tone ? ` tone-${item.tone}` : ''}`}>{item.value}</span>
                </div>
              ))}
            </div>

            {hovered ? (
              <div className="lpg-widget-actions">
                <button
                  type="button"
                  className="lpg-widget-btn"
                  title="打开悬浮条设置"
                  onClick={openSettings}
                >
                  ⚙
                </button>
                <button
                  type="button"
                  className="lpg-widget-btn"
                  title="隐藏悬浮条"
                  onClick={hideWidget}
                >
                  ×
                </button>
              </div>
            ) : null}
          </>
        )}
      </div>
    </div>
  );
}

/**
 * DesktopWidgetSettingsCard 渲染设置页中的「桌面 Mini 悬浮条」配置卡片。
 */
export function DesktopWidgetSettingsCard({
  onToast,
}: {
  onToast: (message: string) => void;
}) {
  const [settings, setSettings] = useState<DesktopWidgetSettings>(defaultDesktopWidgetSettings);
  const [desktopAvailable, setDesktopAvailable] = useState(false);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const menuBarMode = settings.dockMode === 'menu_bar';

  const load = async () => {
    try {
      const res = await fetchWithTimeout(`${API_BASE}/__settings/desktop-widget`, { cache: 'no-store' }, 5000);
      if (!res.ok) return;
      const data = (await res.json()) as { settings: DesktopWidgetSettings; desktopAvailable: boolean };
      if (data?.settings) setSettings(data.settings);
      setDesktopAvailable(Boolean(data?.desktopAvailable));
    } catch {
      // 忽略加载瞬时错误。
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, []);

  const patchWidget = async (patch: Record<string, unknown>, notice?: string) => {
    setSaving(true);
    try {
      const res = await fetchWithTimeout(
        `${API_BASE}/__settings/desktop-widget`,
        {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(patch),
        },
        5000,
      );
      if (!res.ok) {
        const msg = await res.text();
        onToast(`保存悬浮条设置失败：${msg}`);
        return;
      }
      const data = (await res.json()) as { settings: DesktopWidgetSettings; desktopAvailable: boolean };
      if (data?.settings) setSettings(data.settings);
      setDesktopAvailable(Boolean(data?.desktopAvailable));
      if (notice) onToast(notice);
    } catch (error) {
      onToast(`保存悬浮条设置失败：${error instanceof Error ? error.message : String(error)}`);
    } finally {
      setSaving(false);
    }
  };

  const toggleMetric = (key: WidgetMetricKey) => {
    const exists = settings.metrics.includes(key);
    if (exists) {
      if (settings.metrics.length <= 1) {
        onToast('至少保留 1 项显示指标');
        return;
      }
      void patchWidget({ metrics: settings.metrics.filter((item) => item !== key) });
      return;
    }
    void patchWidget({ metrics: [...settings.metrics, key] });
  };

  const moveMetric = (key: WidgetMetricKey, delta: -1 | 1) => {
    const idx = settings.metrics.indexOf(key);
    if (idx < 0) return;
    const nextIdx = idx + delta;
    if (nextIdx < 0 || nextIdx >= settings.metrics.length) return;
    const next = settings.metrics.slice();
    const [picked] = next.splice(idx, 1);
    next.splice(nextIdx, 0, picked);
    void patchWidget({ metrics: next });
  };

  return (
    <div className="card panel">
      <div className="panel-header">
        <div>
          <h2 className="panel-title">桌面 Mini 悬浮条</h2>
          <p className="panel-desc">在 macOS 顶部菜单栏右侧或桌面悬浮显示紧凑纯数据胶囊条，实时展示每次调用后的输出速度、Token 与缓存命中率等指标。</p>
        </div>
        <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
          <Badge tone={settings.enabled ? (desktopAvailable ? 'green' : 'amber') : 'slate'}>
            {settings.enabled ? (desktopAvailable ? (menuBarMode ? '菜单栏已开启' : '悬浮已开启') : '仅桌面端生效') : '已关闭'}
          </Badge>
          <a className="btn btn-sm" href="/widget" target="_blank" rel="noreferrer">预览样式</a>
        </div>
      </div>

      <div className="mon-set-switches">
        <Switch
          checked={settings.enabled}
          label="开启桌面 Mini 悬浮条（可选择自由悬浮或固定在顶部菜单栏右侧）"
          disabled={loading || saving}
          onChange={(enabled) => void patchWidget({ enabled }, enabled ? '已开启桌面 Mini 悬浮条' : '已关闭桌面 Mini 悬浮条')}
        />
        <Switch
          checked={settings.ignoreBackground}
          label="忽略后台请求（记忆整理、健康探活、路由测试等不顶掉主对话数据）"
          disabled={loading || saving}
          onChange={(ignoreBackground) => void patchWidget({ ignoreBackground })}
        />
      </div>

      <div className="detail-section">
        <div className="detail-section-title">显示指标与顺序（至少保留 1 项）</div>
        {settings.metrics.length > 0 ? (
          <div className="widget-selected-order">
            {settings.metrics.map((key, idx) => {
              const meta = WIDGET_METRIC_OPTIONS.find((opt) => opt.key === key);
              return (
                <div className="widget-order-chip" key={key}>
                  <span>{meta?.label || key}</span>
                  <button
                    type="button"
                    className="widget-chip-move"
                    disabled={saving || idx === 0}
                    title="左移"
                    onClick={() => moveMetric(key, -1)}
                  >
                    ‹
                  </button>
                  <button
                    type="button"
                    className="widget-chip-move"
                    disabled={saving || idx === settings.metrics.length - 1}
                    title="右移"
                    onClick={() => moveMetric(key, 1)}
                  >
                    ›
                  </button>
                </div>
              );
            })}
          </div>
        ) : null}
        <div className="widget-metric-grid">
          {WIDGET_METRIC_OPTIONS.map((opt) => {
            const active = settings.metrics.includes(opt.key);
            return (
              <label key={opt.key} className={`widget-metric-option${active ? ' active' : ''}`}>
                <input
                  type="checkbox"
                  checked={active}
                  disabled={loading || saving}
                  onChange={() => toggleMetric(opt.key)}
                />
                <span>{opt.label}</span>
              </label>
            );
          })}
        </div>
      </div>

      <div className="detail-section">
        <div className="detail-section-title">停靠位置与外观</div>
        <div className="form-grid compact single-line">
          <label className="field">
            <span>停靠方式</span>
            <select
              value={settings.dockMode || 'floating'}
              disabled={loading || saving}
              onChange={(event) => void patchWidget({ dockMode: event.target.value }, event.target.value === 'menu_bar' ? '已切换为顶部菜单栏右侧模式' : '已切换为自由悬浮模式')}
            >
              <option value="floating">自由悬浮（可拖动，记住上次位置）</option>
              <option value="menu_bar">固定在顶部菜单栏右侧</option>
            </select>
          </label>
          {!menuBarMode ? (
            <>
              <label className="field">
                <span>调用结束后的停留方式</span>
                <select
                  value={settings.idleBehavior}
                  disabled={loading || saving}
                  onChange={(event) => void patchWidget({ idleBehavior: event.target.value })}
                >
                  <option value="sticky">常驻显示最近一笔结果</option>
                  <option value="auto_hide">停留数秒后自动折叠成小点</option>
                </select>
              </label>
              {settings.idleBehavior === 'auto_hide' ? (
                <label className="field">
                  <span>停留秒数（1–300）</span>
                  <input
                    type="number"
                    min={1}
                    max={300}
                    value={settings.holdSeconds}
                    disabled={loading || saving}
                    onChange={(event) => {
                      const next = Math.max(1, Math.min(300, Number(event.target.value) || 15));
                      setSettings((cur) => ({ ...cur, holdSeconds: next }));
                    }}
                    onBlur={() => void patchWidget({ holdSeconds: settings.holdSeconds })}
                  />
                </label>
              ) : null}
              <label className="field">
                <span>胶囊背景透明度（{settings.opacity}%）</span>
                <input
                  type="range"
                  min={55}
                  max={100}
                  value={settings.opacity}
                  disabled={loading || saving}
                  onChange={(event) => {
                    const next = Math.max(55, Math.min(100, Number(event.target.value) || 92));
                    setSettings((cur) => ({ ...cur, opacity: next }));
                  }}
                  onMouseUp={() => void patchWidget({ opacity: settings.opacity })}
                  onKeyUp={() => void patchWidget({ opacity: settings.opacity })}
                />
              </label>
            </>
          ) : null}
        </div>
        {menuBarMode ? (
          <div className="hint-text">
            菜单栏模式会常驻 macOS 顶部右侧状态区，使用系统原生菜单栏样式；为控制宽度，菜单栏最多展示前 4 项已选指标。点击菜单栏项可选择打开控制台、悬浮条设置、切回自由悬浮或隐藏。
          </div>
        ) : null}
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginTop: 8, gap: 12 }}>
          <span className="hint-text" style={{ margin: 0 }}>
            {desktopAvailable
              ? menuBarMode
                ? '固定在顶部菜单栏右侧，不占用桌面空间；切回自由悬浮后会恢复上次保存的位置。'
                : '按住悬浮条任意区域可拖到屏幕任意角落；菜单栏「网关 → 切换桌面 Mini 悬浮条」也可快速开关。'
              : '当前在浏览器或无头服务运行，菜单栏/悬浮置顶仅在 macOS 桌面 App 中生效（仍可通过右上角预览样式）。'}
          </span>
          {!menuBarMode ? (
            <button
              type="button"
              className="btn btn-sm"
              disabled={loading || saving}
              onClick={() => void patchWidget({ resetPosition: true }, '已重置悬浮条默认位置')}
            >
              重置位置
            </button>
          ) : null}
        </div>
      </div>
    </div>
  );
}
