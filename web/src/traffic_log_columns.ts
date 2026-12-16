type TrafficLogColumn = {
  label: string;
  minWidth: number;
  grow?: number;
  numeric?: boolean;
  title?: string;
};

// 定义顺序就是默认顺序；ID 用于持久化，不受列名文案改动影响。
const TRAFFIC_LOG_COLUMNS = {
  time: { label: '时间', minWidth: 66 },
  key: { label: '密钥', minWidth: 88, grow: 1 },
  requestedModel: { label: '请求模型', minWidth: 132, grow: 1.15 },
  effectiveModel: { label: '实际模型', minWidth: 112, grow: 1 },
  reasoning: { label: '推理强度', minWidth: 78, title: '上游实际收到的推理设置' },
  provider: { label: '供应商 · 账号', minWidth: 172, grow: 1.4, title: '实际承接这条请求的 Provider 与账号；带「备N」标记的是首选未服务、由备选第 N 位接的；序号绑定模式显示 pN，表示固定第 N 行' },
  // 链路只在父子网关场景下有内容：84px 放得下「直连」或 ←…abcdef 一类缩写。
  peer: { label: '链路', minWidth: 84, title: '这条请求的来路与去向：←下游网关 ID 表示由它送进来，→上游网关 ID 表示本机转给了它；「—」表示旧日志没有链路元数据，无法判定是否直连' },
  protocol: { label: '协议', minWidth: 98 },
  input: { label: '输入', minWidth: 66, numeric: true },
  output: { label: '输出', minWidth: 66, numeric: true },
  cacheWrite: { label: '缓存写入', minWidth: 76, numeric: true, title: '写入提示缓存的 token（已含在输入里）' },
  cacheRead: { label: '缓存读取', minWidth: 76, numeric: true, title: '命中缓存读取的 token（已含在输入里）' },
  latency: { label: '耗时', minWidth: 76, numeric: true },
  speed: { label: '速度', minWidth: 98, numeric: true },
  cost: { label: '成本', minWidth: 72, numeric: true, title: '按价格行折算的成本；未计价的请求显示「未计价」而不是 $0' },
  status: { label: '状态', minWidth: 56 },
} satisfies Record<string, TrafficLogColumn>;

export type TrafficLogColumnID = keyof typeof TRAFFIC_LOG_COLUMNS;
export type TrafficLogColumnLayout = readonly Readonly<{ id: TrafficLogColumnID; visible: boolean }>[];

export const DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT: TrafficLogColumnLayout =
  (Object.keys(TRAFFIC_LOG_COLUMNS) as TrafficLogColumnID[]).map((id) => ({ id, visible: true }));
const STORAGE_PREFIX = 'llm-gateway-traffic-log-columns:v1:';

/** 返回表头、设置列表和宽度计算共用的列定义。 */
export function trafficLogColumn(id: TrafficLogColumnID): TrafficLogColumn {
  return TRAFFIC_LOG_COLUMNS[id];
}

/** 丢掉无效、废弃或重复的列，保留原有偏好，新列追加到末尾且默认显示。 */
export function normalizeTrafficLogColumnLayout(value: unknown): TrafficLogColumnLayout {
  if (!Array.isArray(value)) return DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
  const seen = new Set<TrafficLogColumnID>();
  const layout: { id: TrafficLogColumnID; visible: boolean }[] = [];
  for (const item of value) {
    const { id, visible } = item ?? {};
    if (typeof id !== 'string' || !Object.hasOwn(TRAFFIC_LOG_COLUMNS, id) || typeof visible !== 'boolean') continue;
    const column = id as TrafficLogColumnID;
    if (seen.has(column)) continue;
    seen.add(column);
    layout.push({ id: column, visible });
  }
  for (const entry of DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT) {
    if (!seen.has(entry.id)) layout.push(entry);
  }
  return layout.some((entry) => entry.visible) ? layout : DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
}

/** 从当前账号的本地偏好恢复列；存储不可用或损坏时沿用默认布局。 */
export function readTrafficLogColumnLayout(scope: string): TrafficLogColumnLayout {
  try {
    const raw = localStorage.getItem(`${STORAGE_PREFIX}${scope}`);
    return raw ? normalizeTrafficLogColumnLayout(JSON.parse(raw)) : DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
  } catch {
    return DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
  }
}

/** 只写列 ID 和显隐，不写日志或服务端配置；恢复默认时清掉本地覆盖。 */
export function writeTrafficLogColumnLayout(scope: string, layout: TrafficLogColumnLayout) {
  try {
    const key = `${STORAGE_PREFIX}${scope}`;
    if (layout === DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT) localStorage.removeItem(key);
    else localStorage.setItem(key, JSON.stringify(layout));
  } catch {
    // 隐私模式或配额不足时仍可在当前页面使用，不让持久化失败阻塞界面。
  }
}

/** 切换显隐而不改变列的位置；防止把最后一个可见列也关掉。 */
export function setTrafficLogColumnVisible(layout: TrafficLogColumnLayout, id: TrafficLogColumnID, visible: boolean): TrafficLogColumnLayout {
  const current = layout.find((entry) => entry.id === id);
  if (!current || current.visible === visible) return layout;
  if (!visible && !layout.some((entry) => entry.id !== id && entry.visible)) return layout;
  return layout.map((entry) => entry.id === id ? { id, visible } : entry);
}

/** 移到给定位置；拖动和上下移按钮共用同一规则，隐藏列也保留自己的顺序。 */
export function moveTrafficLogColumn(layout: TrafficLogColumnLayout, id: TrafficLogColumnID, destination: number): TrafficLogColumnLayout {
  const from = layout.findIndex((entry) => entry.id === id);
  if (from < 0 || from === destination || !Number.isInteger(destination) || destination < 0 || destination >= layout.length) return layout;
  const next = [...layout];
  const [entry] = next.splice(from, 1);
  next.splice(destination, 0, entry);
  return next;
}

/** 只把可见列交给表头与各行，宽度和滚动下限都按实际选中的列算。 */
export function trafficLogColumnGrid(layout: TrafficLogColumnLayout) {
  const ids = layout.filter((entry) => entry.visible).map((entry) => entry.id);
  const columns = ids.map(trafficLogColumn);
  return {
    ids,
    template: columns.map(({ minWidth, grow }) => grow ? `minmax(${minWidth}px, ${grow}fr)` : `${minWidth}px`).join(' '),
    trackWidth: columns.reduce((sum, column) => sum + column.minWidth, 0),
    gapCount: Math.max(0, columns.length - 1),
  };
}
