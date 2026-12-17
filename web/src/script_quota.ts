// 自定义连接器额度面板的纯数据归一化工具。
//
// 连接器通过 ProviderScript.quotaPath 返回标准额度报表；不同上游可能只给金额、
// 只给百分比，或多个窗口。这里只在数学上唯一时补缺省字段，避免把未知值显示成 0。
import type {ProviderScriptQuotaReport, ProviderScriptQuotaWindow} from './types';

export type ScriptQuotaMetrics = {
  currency?: string;
  total?: number;
  used?: number;
  remaining?: number;
  usedPercent?: number;
  remainingPercent?: number;
  resetsAt?: string;
};

export type ScriptQuotaRow = ScriptQuotaMetrics & {
  key: string;
  label: string;
};

/** 只接受有限数字；缺失或非有限值一律视为未知。 */
function finiteQuotaNumber(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined;
}

/** 清理空白文本；空串返回 undefined，避免渲染空标签。 */
function quotaText(value: unknown): string | undefined {
  const text = typeof value === 'string' ? value.trim() : '';
  return text || undefined;
}

/** 归一化单个额度对象：显式值优先，只推导可由已知字段唯一确定的缺项。 */
export function normalizeScriptQuotaMetrics(input: ScriptQuotaMetrics): ScriptQuotaMetrics {
  let total = finiteQuotaNumber(input.total);
  let used = finiteQuotaNumber(input.used);
  let remaining = finiteQuotaNumber(input.remaining);
  let usedPercent = finiteQuotaNumber(input.usedPercent);
  let remainingPercent = finiteQuotaNumber(input.remainingPercent);
  if (total != null) {
    if (used == null && remaining != null) used = total - remaining;
    if (remaining == null && used != null) remaining = total - used;
    if (total > 0) {
      if (usedPercent == null && used != null) usedPercent = used / total * 100;
      if (remainingPercent == null && remaining != null) remainingPercent = remaining / total * 100;
    }
  }
  if (usedPercent == null && remainingPercent != null) usedPercent = 100 - remainingPercent;
  if (remainingPercent == null && usedPercent != null) remainingPercent = 100 - usedPercent;
  return {
    currency: quotaText(input.currency),
    total,
    used,
    remaining,
    usedPercent,
    remainingPercent,
    resetsAt: quotaText(input.resetsAt),
  };
}

/** 判断一组归一化结果是否包含任何可展示的额度数字。 */
function hasQuotaMetrics(metrics: ScriptQuotaMetrics): boolean {
  return metrics.total != null || metrics.used != null || metrics.remaining != null ||
    metrics.usedPercent != null || metrics.remainingPercent != null;
}

/** 将标准报表折叠为 UI 可渲染的额度行；不可用、空数据或无接口时不产生任何行。 */
export function buildScriptQuotaRows(report?: ProviderScriptQuotaReport | null): ScriptQuotaRow[] {
  if (!report?.available) return [];
  const windows = (report.windows || []).filter((item): item is ProviderScriptQuotaWindow => Boolean(item));
  const rows: ScriptQuotaRow[] = [];
  windows.forEach((window, index) => {
    const metrics = normalizeScriptQuotaMetrics({
      ...window,
      currency: window.currency || report.currency,
    });
    if (!hasQuotaMetrics(metrics)) return;
    const label = quotaText(window.label) || quotaText(window.id) || `额度 ${index + 1}`;
    rows.push({key: `window-${window.id || index}`, label, ...metrics});
  });
  if (rows.length > 0) return rows;
  const primary = normalizeScriptQuotaMetrics(report);
  if (!hasQuotaMetrics(primary)) return [];
  return [{key: 'primary', label: primary.currency ? '账户额度' : '总额度', ...primary}];
}

/** 取一行用于进度条的已用百分比；显式/推导字段都没有时返回 null。 */
export function scriptQuotaUsedPercent(row: ScriptQuotaRow): number | null {
  const value = finiteQuotaNumber(row.usedPercent) ??
    (row.remainingPercent != null ? 100 - row.remainingPercent : undefined);
  return value != null && Number.isFinite(value) ? value : null;
}

/** 给整数部分补千分位，保证不同 Node/浏览器输出一致。 */
function groupQuotaDigits(text: string): string {
  const [whole, fraction] = text.split('.');
  const grouped = whole.replace(/\B(?=(\d{3})+(?!\d))/g, ',');
  return fraction ? `${grouped}.${fraction}` : grouped;
}

/** 格式化金额/额度数值：≥1 保留两位小数，小于 1 保留最多四位小数。 */
export function formatScriptQuotaAmount(value?: number, currency?: string): string {
  if (value == null || !Number.isFinite(value)) return '';
  const digits = Math.abs(value) >= 1 || value === 0 ? 2 : 4;
  const formatted = groupQuotaDigits(value.toFixed(digits));
  const code = (currency || '').trim().toUpperCase();
  const symbol = code === 'USD' ? '$' : (code === 'CNY' || code === 'RMB') ? '¥'
    : code === 'EUR' ? '€' : code === 'GBP' ? '£' : '';
  if (symbol) return `${symbol}${formatted}`;
  return code ? `${formatted} ${code}` : formatted;
}

/** 生成额度行的金额摘要：剩余优先，完整金额放进 hover title。 */
export function scriptQuotaAmountNote(row: ScriptQuotaRow): string {
  const parts: string[] = [];
  const remaining = formatScriptQuotaAmount(row.remaining, row.currency);
  const used = formatScriptQuotaAmount(row.used, row.currency);
  const total = formatScriptQuotaAmount(row.total, row.currency);
  if (remaining) parts.push(`剩余 ${remaining}`);
  if (used) parts.push(`已用 ${used}`);
  if (total) parts.push(`总额 ${total}`);
  return parts.join(' · ');
}
