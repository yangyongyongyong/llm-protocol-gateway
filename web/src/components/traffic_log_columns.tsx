import {useEffect, useId, useLayoutEffect, useRef, useState} from 'react';
import {
  DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT,
  moveTrafficLogColumn,
  readTrafficLogColumnLayout,
  setTrafficLogColumnVisible,
  trafficLogColumn,
  type TrafficLogColumnID,
  type TrafficLogColumnLayout,
  writeTrafficLogColumnLayout,
} from '../traffic_log_columns';

/** 按当前账号恢复偏好；不把筛选、翻页或实时轮询的状态写入列设置。 */
export function useTrafficLogColumnLayout(scope?: string) {
  const [preference, setPreference] = useState(() => {
    const initialScope = scope ?? 'anon';
    return { scope: initialScope, layout: readTrafficLogColumnLayout(initialScope) };
  });
  // 轮询偶尔拿不到鉴权状态时沿用现有布局；确认切换账号后在呈现前恢复新账号的偏好。
  if (scope !== undefined && preference.scope !== scope) {
    setPreference({ scope, layout: readTrafficLogColumnLayout(scope) });
  }

  /** 仅在用户编辑时写本地偏好；读取和轮询不触发写入。 */
  function updateLayout(layout: TrafficLogColumnLayout) {
    setPreference({ scope: preference.scope, layout });
    writeTrafficLogColumnLayout(preference.scope, layout);
  }

  return [preference.layout, updateLayout, preference.scope] as const;
}

/** 让用户在查看日志的同时勾选列、拖动调序或用键盘操作；更改立即生效。 */
export function TrafficLogColumnSettings({ layout, onChange }: {
  layout: TrafficLogColumnLayout;
  onChange: (layout: TrafficLogColumnLayout) => void;
}) {
  const [open, setOpen] = useState(false);
  const [dragged, setDragged] = useState<TrafficLogColumnID | null>(null);
  const [dropTarget, setDropTarget] = useState<TrafficLogColumnID | null>(null);
  const rootRef = useRef<HTMLDivElement>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const moveFocusRef = useRef<HTMLButtonElement | null>(null);
  const popoverID = useId();
  const titleID = `${popoverID}-title`;
  const visibleCount = layout.filter(({ visible }) => visible).length;
  const dragIndex = layout.findIndex(({ id }) => id === dragged);

  /** 清理一次拖动的来源与落点，取消或放下后不会留下标记。 */
  function endDrag() {
    setDragged(null);
    setDropTarget(null);
  }

  /** 关闭设置；Esc 或点完成时把键盘焦点还给入口。 */
  function close(restoreFocus = false) {
    setOpen(false);
    endDrag();
    if (restoreFocus) buttonRef.current?.focus({ preventScroll: true });
  }

  useEffect(() => {
    if (!open) return;
    headingRef.current?.focus({ preventScroll: true });
    /** 点击外部关闭，但让外部控件照常获得焦点。 */
    function dismissOutside(event: PointerEvent) {
      if (event.target instanceof Node && !rootRef.current?.contains(event.target)) close();
    }
    document.addEventListener('pointerdown', dismissOutside, true);
    return () => document.removeEventListener('pointerdown', dismissOutside, true);
  }, [open]);

  useLayoutEffect(() => {
    const button = moveFocusRef.current;
    if (!button) return;
    moveFocusRef.current = null;
    // React 移动 DOM 节点时浏览器可能丢焦点。移到边界后原按钮会禁用，接到同一行另一个箭头。
    const target = button.disabled ? button.parentElement?.querySelector<HTMLButtonElement>('button:not(:disabled)') : button;
    target?.focus();
  }, [layout]);

  /** 在列表中移动指定列，键盘调序时让焦点跟着该列走。 */
  function move(id: TrafficLogColumnID, index: number, button?: HTMLButtonElement) {
    const next = moveTrafficLogColumn(layout, id, index);
    if (next === layout) return;
    if (button && document.activeElement === button) moveFocusRef.current = button;
    onChange(next);
  }

  return <div
    className="traffic-column-settings"
    ref={rootRef}
    onBlur={(event) => {
      if (open && event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) close();
    }}
    onKeyDown={(event) => {
      if (!open || event.key !== 'Escape') return;
      event.preventDefault();
      event.stopPropagation();
      close(true);
    }}
  >
    <button
      type="button"
      className={`traffic-column-trigger${open ? ' open' : ''}`}
      ref={buttonRef}
      aria-haspopup="dialog"
      aria-expanded={open}
      aria-controls={open ? popoverID : undefined}
      onClick={() => { if (open) close(); else setOpen(true); }}
    >
      <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
        <rect x="3.5" y="5" width="17" height="14" rx="2" />
        <path d="M3.5 9h17M10 9v10M15 9v10" />
      </svg>
      列设置
    </button>

    {open ? <div className="traffic-columns-pop" id={popoverID} role="dialog" aria-labelledby={titleID}>
      <div className="traffic-columns-head">
        <h3 ref={headingRef} id={titleID} tabIndex={-1}>日志列</h3>
        <span role="status">已显示 {visibleCount} / {layout.length} 列</span>
      </div>
      <p className="traffic-columns-hint">勾选要显示的列，拖动或用箭头调整顺序。</p>
      <ol
        className="traffic-columns-list"
        role="list"
        aria-label="日志列从左到右的顺序"
        onDragLeave={(event) => {
          if (!(event.relatedTarget instanceof Node) || !event.currentTarget.contains(event.relatedTarget)) setDropTarget(null);
        }}
      >
        {layout.map(({ id, visible }, index) => {
          const { label } = trafficLogColumn(id);
          const lastVisible = visible && visibleCount === 1;
          const dropSide = dropTarget === id ? (dragIndex < index ? ' drop-after' : ' drop-before') : '';
          return <li
            key={id}
            className={`traffic-column-option${dragged === id ? ' dragging' : ''}${dropSide}`}
            onDragOver={(event) => {
              if (!dragged) return;
              event.preventDefault();
              event.dataTransfer.dropEffect = 'move';
              setDropTarget(dragged === id ? null : id);
            }}
            onDrop={(event) => {
              if (!dragged) return;
              event.preventDefault();
              move(dragged, index);
              endDrag();
            }}
          >
            <span
              className="traffic-column-grip"
              draggable
              aria-hidden="true"
              title={`拖动${label}列`}
              onDragStart={(event) => {
                event.dataTransfer.effectAllowed = 'move';
                // WebKit 需要写入数据才会开始原生拖放；内容只是稳定的列 ID。
                event.dataTransfer.setData('text/plain', id);
                setDragged(id);
              }}
              onDragEnd={endDrag}
            >
              <svg width="14" height="14" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true">
                <circle cx="5.5" cy="3.5" r="1" /><circle cx="10.5" cy="3.5" r="1" />
                <circle cx="5.5" cy="8" r="1" /><circle cx="10.5" cy="8" r="1" />
                <circle cx="5.5" cy="12.5" r="1" /><circle cx="10.5" cy="12.5" r="1" />
              </svg>
            </span>
            <label className="traffic-column-check" title={lastVisible ? '至少保留一列' : undefined}>
              <input type="checkbox" checked={visible} disabled={lastVisible} onChange={(event) => onChange(setTrafficLogColumnVisible(layout, id, event.target.checked))} />
              <span>{label}</span>
            </label>
            <div className="traffic-column-moves">
              {([-1, 1] as const).map((step) => {
                const action = `${step === -1 ? '上移' : '下移'}${label}列`;
                const nextIndex = index + step;
                return <button
                  className="mini-btn traffic-column-move"
                  type="button"
                  key={step}
                  title={action}
                  aria-label={action}
                  disabled={nextIndex < 0 || nextIndex >= layout.length}
                  onClick={(event) => move(id, nextIndex, event.currentTarget)}
                >
                  <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
                    <path d={step === -1 ? 'M12 19V5M6 11l6-6 6 6' : 'M12 5v14m-6-6 6 6 6-6'} />
                  </svg>
                </button>;
              })}
            </div>
          </li>;
        })}
      </ol>
      <div className="traffic-columns-foot">
        <button type="button" className="mini-btn" onClick={() => onChange(DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT)}>恢复默认</button>
        <button type="button" className="btn btn-sm" onClick={() => close(true)}>完成</button>
      </div>
    </div> : null}
  </div>;
}
