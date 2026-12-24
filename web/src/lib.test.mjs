// lib.tsx 纯函数的回归测试。前端没有测试运行器（web/package.json 只有 tsc + vite），
// 所以这里用 node:test 直接跑：把真实的 lib.tsx 用 tsc 编成 ESM 再去调用，
// 测的是仓库里那份代码本身，不是它的复制品。
//
//   node --test web/src/lib.test.mjs
//
// 编译产物落在系统临时目录，不会进仓库，也不会被 vite 打进 web/dist（只有
// index.html 是入口）。
import {test} from 'node:test';
import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {dirname, join} from 'node:path';
import {fileURLToPath, pathToFileURL} from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
const webDir = dirname(here);
// tsc 直接用 node 跑它的 JS 入口：Windows 上 .bin/tsc.cmd 没法被 execFile 直接 spawn。
const tsc = join(webDir, 'node_modules', 'typescript', 'bin', 'tsc');
const outDir = mkdtempSync(join(tmpdir(), 'gw-lib-test-'));
process.on('exit', () => rmSync(outDir, {recursive: true, force: true}));

// 拿一个测试替身顶掉 lib.tsx 里的 react：这里只测纯函数，不渲染组件。
// （编译产物在系统临时目录，解析不到 web/node_modules，所以连加载器一起钉。）
writeFileSync(join(outDir, 'package.json'), JSON.stringify({type: 'module'}));
const stubDir = join(outDir, 'node_modules', 'react');
mkdirSync(stubDir, {recursive: true});
writeFileSync(join(stubDir, 'package.json'), JSON.stringify({name: 'react', type: 'module', main: 'index.js', exports: {
  '.': './index.js',
  './jsx-runtime': './jsx-runtime.js',
  './jsx-dev-runtime': './jsx-runtime.js',
}}));
writeFileSync(join(stubDir, 'jsx-runtime.js'), `
export const Fragment = (props) => props.children;
export const jsx = (type, props) => ({type, props});
export const jsxs = jsx;
export const jsxDEV = jsx;
`);
writeFileSync(join(stubDir, 'index.js'), `
export const createContext = (value) => ({Provider: ({children}) => children, _value: value});
export const useContext = () => undefined;
export const useState = (value) => [typeof value === 'function' ? value() : value, () => {}];
export const useEffect = () => {};
export const useLayoutEffect = () => {};
export const useMemo = (fn) => fn();
export const useCallback = (fn) => fn;
export const useRef = (value) => ({current: value});
export const useId = () => 'id';
export const Fragment = (props) => props.children;
export default {};
`);

execFileSync(process.execPath, [
  tsc,
  '--target', 'es2022', '--module', 'es2022', '--moduleResolution', 'bundler',
  '--jsx', 'react-jsx', '--skipLibCheck', '--ignoreConfig', '--outDir', outDir, join(here, 'lib.tsx'), join(here, 'pollers.ts'), join(here, 'usage_poll.ts'), join(here, 'model_merge.ts'), join(here, 'traffic_log_columns.ts'), join(here, 'components', 'terminal_auth.tsx')
  , join(here, 'script_quota.ts')
], {cwd: webDir, stdio: 'inherit'});
const lib = await import(pathToFileURL(join(outDir, 'lib.js')).href);
const scriptQuota = await import(pathToFileURL(join(outDir, 'script_quota.js')).href);
// 编译产物里的 import './lib' 没有扩展名，ESM 解析不了：把它补成 './lib.js'。
writeFileSync(join(outDir, 'pollers.js'), readFileSync(join(outDir, 'pollers.js'), 'utf8').replace("from './lib'", "from './lib.js'"));
const pollers = await import(pathToFileURL(join(outDir, 'pollers.js')).href);
const usagePoll = await import(pathToFileURL(join(outDir, 'usage_poll.js')).href);
const modelMerge = await import(pathToFileURL(join(outDir, 'model_merge.js')).href);
const logColumns = await import(pathToFileURL(join(outDir, 'traffic_log_columns.js')).href);
const {TerminalAuthGate} = await import(pathToFileURL(join(outDir, 'components', 'terminal_auth.js')).href);

/** 收集真正渲染出来的密码表单输入，不把信任设备复选框算作账号输入。 */
function consoleAuthFields(node) {
  if (Array.isArray(node)) return node.flatMap(consoleAuthFields);
  if (!node?.props) return [];
  if (node.type === 'input' && node.props.type !== 'checkbox') return [node.props['aria-label']];
  return consoleAuthFields(node.props.children);
}

test('公网未设内置 admin 也只渲染账号与密码；仅允许初始化的入口显示两次新密码', () => {
  for (const [status, mode, labels] of [
    [null, 'login', ['账号', '密码']],
    [{configured: false}, 'login', ['账号', '密码']],
    [{configured: true, canManagePasswords: false, canSetupAdminPassword: false}, 'login', ['账号', '密码']],
    [{configured: false, canManagePasswords: false, canSetupAdminPassword: false}, 'login', ['账号', '密码']],
    [{configured: false, canManagePasswords: true, canSetupAdminPassword: false}, 'login', ['账号', '密码']],
    [{configured: false, canManagePasswords: true, canSetupAdminPassword: true}, 'setup', ['新密码', '确认密码']],
  ]) {
    const actualMode = lib.consoleAuthMode(status);
    assert.equal(actualMode, mode);
    const tree = TerminalAuthGate({authSetupMode: actualMode === 'setup', authUsername: '', authPassword: '', authPasswordConfirm: '', loginHint: '', trustDevice: false});
    assert.deepEqual(consoleAuthFields(tree), labels);
  }
});

test('新建 API 密钥默认调度模式为 provider_index', () => {
  assert.equal(lib.DEFAULT_NEW_API_KEY_SCHEDULE_MODE, 'provider_index');
});

test('新建 API 密钥默认思考深度为 max', () => {
  assert.equal(lib.DEFAULT_NEW_API_KEY_THINKING_DEPTH, 'max');
  assert.ok(lib.SELECTABLE_THINKING_DEPTHS.includes(lib.DEFAULT_NEW_API_KEY_THINKING_DEPTH));
});

test('GatewayState 归一化：Provider 分组缺省为空数组', () => {
  const state = lib.normalizeGatewayState({providers: [{id: 'p1', name: 'p1', groupId: 'g1'}]});
  assert.deepEqual(state.providerGroups, []);
  assert.deepEqual(state.customProviders, []);
  assert.equal(state.providers[0].groupId, 'g1');
  assert.deepEqual(lib.normalizeGatewayState({providerGroups: [{id: 'g1', name: 'G', position: 0}], providers: []}).providerGroups, [{id: 'g1', name: 'G', position: 0}]);
});

test('cloudflareAuthPollOutcome: 授权成功就收尾，不再等待', () => {
  assert.equal(lib.cloudflareAuthPollOutcome({authorized: true, elapsedMs: 0, timeoutMs: 600000}), 'authorized');
  // 超时与授权同时成立时，授权优先：用户刚点完授权不该被判超时。
  assert.equal(lib.cloudflareAuthPollOutcome({authorized: true, elapsedMs: 700000, timeoutMs: 600000}), 'authorized');
});

test('API 日志主行能列出真实失败过的候选，不把失败藏进详情', () => {
  const providers = [
    {id: 'muse', name: 'OpenCode Go', protocol: 'openai_chat'},
    {id: 'tuya', name: '公司月度api', protocol: 'openai_responses'},
  ];
  const log = {
    status: 200, providerId: 'tuya', model: 'p1[1m] -> deepseek-v4.1-flash',
    analysis: { attempts: [
      {providerId: 'muse', model: 'muse-ember-1.1-free', status: 400, reason: 'native_passthrough_failed', deferred: true, error: 'reasoning item not found'},
      {providerId: 'muse', model: 'muse-ember-1.1-free', reason: 'transport_error', error: 'additionalProperties required'},
      {providerId: 'tuya', model: 'deepseek-v4.1-flash', status: 200, reason: 'served'},
    ]},
  };
  const failed = lib.trafficLogFailedAttempts(log);
  assert.equal(failed.length, 2);
  assert.equal(failed[0].providerId, 'muse');
  const title = lib.trafficLogFailedAttemptsTitle(log, providers);
  assert.ok(title.includes('失败'));
  assert.ok(title.includes('muse-ember-1.1-free'));
  assert.ok(title.includes('reasoning item not found'));
  assert.ok(title.includes('additionalProperties required'));
  assert.equal(lib.trafficLogFailedAttempts({analysis: {attempts: [{providerId: 'muse', skipped: true, reason: 'disabled'}, {providerId: 'tuya', status: 200, reason: 'served'}]}}).length, 0);
});

test('上下文超限后自动压缩重试不算失败候选', () => {
  const log = {
    status: 200,
    providerId: 'opencode-go',
    analysis: {attempts: [
      {providerId: 'opencode-go', status: 200, reason: 'served'},
      {providerId: 'opencode-go', status: 400, reason: 'context_compacted', deferred: true},
      {providerId: 'opencode-go', status: 200, reason: 'served'},
    ]},
  };
  assert.equal(lib.trafficLogFailedAttempts(log).length, 0);
});

test('isTrafficLogError: 成功响应里的 <nil> 和客户端 499 都不算错误', () => {
  assert.equal(lib.isTrafficLogError({status: 200, errorDescription: '<nil>'}), false);
  assert.equal(lib.isTrafficLogError({status: 200, errorDescription: ''}), false);
  assert.equal(lib.isTrafficLogError({status: 200, errorDescription: 'boom'}), true);
  assert.equal(lib.isTrafficLogError({status: 500}), true);
  assert.equal(lib.isTrafficLogCanceled({status: 499}), true);
  assert.equal(lib.isTrafficLogError({status: 499, errorDescription: 'context canceled'}), false);
  assert.equal(lib.statusTone(499), 'slate');
});

test('API 日志区分 HTTP 200 流失败、未知用量与真实零用量', () => {
  const empty = {status: 200, inputTokens: 0, outputTokens: 0};
  const failed = {...empty, errorDescription: 'upstream unavailable', analysis: {streamFailed: true, usageUnknown: true}};
  assert.equal(lib.isTrafficLogSuccess(failed), false);
  assert.equal(lib.isTrafficLogError(failed), true);
  assert.equal(lib.explainTrafficLogStatus(failed).category, '流失败');
  assert.equal(lib.explainTrafficLogStatus({...failed, status: 499}).category, lib.explainHttpStatus(499).category);
  const diagnostic = JSON.parse(lib.formatTrafficLogJSON(failed));
  assert.equal(diagnostic.status, 200);
  assert.equal(diagnostic.streamFailed, true);
  assert.deepEqual(diagnostic.tokens, {input: null, output: null, cache: null, cacheWrite: null});
  assert.match(lib.formatTrafficLogDetail(failed), /in=未知 out=未知/);
  assert.equal(lib.trafficLogTokens(empty).input, 0);
  assert.equal(lib.isTrafficLogSuccess(empty), true);
});

test('API 日志：默认列顺序不变，隐藏与移动同步改变网格且允许重新显示', () => {
  const defaults = logColumns.DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
  const initial = logColumns.trafficLogColumnGrid(defaults);
  assert.deepEqual(initial.ids, [
    'time', 'key', 'requestedModel', 'effectiveModel', 'reasoning', 'provider', 'peer', 'protocol',
    'input', 'output', 'cacheWrite', 'cacheRead', 'latency', 'speed', 'cost', 'status',
  ]);
  let layout = logColumns.setTrafficLogColumnVisible(defaults, 'key', false);
  layout = logColumns.moveTrafficLogColumn(layout, 'status', 0);
  const custom = logColumns.trafficLogColumnGrid(layout);
  assert.deepEqual(custom.ids.slice(0, 3), ['status', 'time', 'requestedModel']);
  assert.ok(!custom.ids.includes('key'));
  assert.ok(custom.template.startsWith('56px 66px minmax(132px, 1.15fr)'));
  assert.equal(custom.trackWidth, initial.trackWidth - 88);
  assert.equal(custom.gapCount, initial.gapCount - 1);
  assert.equal(logColumns.moveTrafficLogColumn(layout, 'status', -1), layout);
  layout = logColumns.moveTrafficLogColumn(layout, 'key', 0);
  assert.equal(logColumns.trafficLogColumnGrid(layout).ids[0], 'status');
  assert.deepEqual(logColumns.trafficLogColumnGrid(logColumns.setTrafficLogColumnVisible(layout, 'key', true)).ids.slice(0, 3), ['key', 'status', 'time']);
  assert.deepEqual(logColumns.trafficLogColumnGrid(defaults), initial);
});

test('API 日志：始终保留一列，无效偏好回退，新列补到旧布局末尾', () => {
  const defaults = logColumns.DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
  const one = defaults.map((entry) => ({...entry, visible: entry.id === 'time'}));
  assert.equal(logColumns.setTrafficLogColumnVisible(one, 'time', false), one);
  assert.deepEqual(logColumns.trafficLogColumnGrid(one), {ids: ['time'], template: '66px', trackWidth: 66, gapCount: 0});
  for (const invalid of [null, {time: true}, defaults.map((entry) => ({...entry, visible: false}))]) {
    assert.equal(logColumns.normalizeTrafficLogColumnLayout(invalid), defaults);
  }
  const legacy = [{id: 'status', visible: true}, {id: 'time', visible: false}];
  const normalized = logColumns.normalizeTrafficLogColumnLayout([
    ...legacy, {id: 'time', visible: true}, {id: 'retired', visible: true},
    {id: '__proto__', visible: true}, {id: 'key', visible: 'false'}, null,
  ]);
  assert.deepEqual(normalized.slice(0, 4), [...legacy, {id: 'key', visible: true}, {id: 'requestedModel', visible: true}]);
  assert.equal(normalized.length, defaults.length);
});

test('API 日志：列偏好按账号恢复，重置清除覆盖，存储故障不影响默认视图', (t) => {
  const storage = new Map();
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
    getItem: (key) => storage.get(key) ?? null,
    setItem: (key, value) => storage.set(key, value),
    removeItem: (key) => storage.delete(key),
  } });
  t.after(() => {
    if (previous) Object.defineProperty(globalThis, 'localStorage', previous);
    else delete globalThis.localStorage;
  });
  const defaults = logColumns.DEFAULT_TRAFFIC_LOG_COLUMN_LAYOUT;
  const custom = logColumns.setTrafficLogColumnVisible(logColumns.moveTrafficLogColumn(defaults, 'status', 0), 'protocol', false);
  logColumns.writeTrafficLogColumnLayout('account-a', custom);
  assert.deepEqual(logColumns.readTrafficLogColumnLayout('account-a'), custom);
  assert.equal(logColumns.readTrafficLogColumnLayout('account-b'), defaults);
  logColumns.writeTrafficLogColumnLayout('account-a', defaults);
  assert.equal(storage.size, 0);
  assert.equal(logColumns.readTrafficLogColumnLayout('account-a'), defaults);
  logColumns.writeTrafficLogColumnLayout('account-a', custom);
  storage.set([...storage.keys()][0], '{坏数据');
  assert.equal(logColumns.readTrafficLogColumnLayout('account-a'), defaults);
  Object.defineProperty(globalThis, 'localStorage', { get() { throw new Error('存储不可用'); } });
  assert.equal(logColumns.readTrafficLogColumnLayout('account-a'), defaults);
  assert.doesNotThrow(() => logColumns.writeTrafficLogColumnLayout('account-a', custom));
});

test('cloudflareAuthPollOutcome: 没授权且未超时继续等，超过时限收尾', () => {
  assert.equal(lib.cloudflareAuthPollOutcome({authorized: false, elapsedMs: 0, timeoutMs: 600000}), 'wait');
  assert.equal(lib.cloudflareAuthPollOutcome({authorized: false, elapsedMs: 600000, timeoutMs: 600000}), 'wait');
  assert.equal(lib.cloudflareAuthPollOutcome({authorized: false, elapsedMs: 600001, timeoutMs: 600000}), 'timeout');
});

// 驱动真实的 runCloudflareAuthPoll（pollers.ts）。两条契约：已授权的控制台查一次
// 就收尾、绝不留下定时器（每次 tick 都 setState 重渲染整个控制台）；检查在飞的
// 时候不叠加第二次（每 2 秒一次请求对慢后端会堆起来）。
function fakePollEnv(authorizedAnswers) {
  const timers = new Map();
  let nextId = 1;
  let calls = 0;
  const settledWith = [];
  return {
    timers,
    settledWith,
    calls: () => calls,
    env: {
      timeoutMs: 600000,
      now: () => 0,
      // 检查是异步的（真的要打后端），结果至少晚一个宏任务回来，和浏览器里
      // 一次网络往返一致：同步 resolve 会让「先查后装」和「先装后查」分辨不出来。
      checkStatus: () => {
        calls += 1;
        const answer = authorizedAnswers[calls - 1] ?? false;
        return new Promise((resolve) => setTimeout(() => resolve(answer), 0));
      },
      installTimer: (tick) => { const id = nextId++; timers.set(id, tick); return id; },
      clearTimer: (id) => { timers.delete(id); },
      onSettled: (authorized) => settledWith.push(authorized),
    },
    fire: () => { for (const tick of [...timers.values()]) tick(); },
  };
}
const settle = () => new Promise((r) => setTimeout(r, 0));

test('已授权：只查一次，收尾为成功，绝不留下定时器', async () => {
  // 这一条同时是旧顺序（先装定时器、再等第一次检查）的反例：那种写法里定时器
  // 在检查回来之前就已装上，收尾时若不在回调里清掉，它就会一直留在表里。
  const f0 = fakePollEnv([true]);
  pollers.runCloudflareAuthPoll(f0.env);
  assert.equal(f0.timers.size, 0, '第一次检查还没回来就装上了定时器：收尾那条路上没人清它');
  await settle();
  const f = fakePollEnv([true]);
  pollers.runCloudflareAuthPoll(f.env);
  await settle();
  assert.equal(f.calls(), 1);
  assert.deepEqual(f.settledWith, [true]);
  assert.equal(f.timers.size, 0, '已授权后不应安装定时器');
  // 即便旧实现装上过一只，收尾后的每一次跳也必须没有任何请求跟出来。
  f.fire();
  f.fire();
  await settle();
  assert.equal(f.calls(), 1, '收尾后定时器仍在校验后端');
});

test('未授权：安装定时器并继续查，授权后停止', async () => {
  const f = fakePollEnv([false, false, true]);
  pollers.runCloudflareAuthPoll(f.env);
  await settle();
  assert.equal(f.timers.size, 1, '未授权时应安装定时器');
  f.fire();
  await settle();
  assert.equal(f.timers.size, 1);
  f.fire();
  await settle();
  assert.equal(f.calls(), 3);
  assert.deepEqual(f.settledWith, [true]);
  assert.equal(f.timers.size, 0, '授权后定时器必须停掉');
});

test('检查还在飞时不叠加第二次，避免慢查询堆积请求', async () => {
  const timers = new Map();
  let nextId = 1;
  let calls = 0;
  let release;
  const gate = new Promise((r) => { release = r; });
  pollers.runCloudflareAuthPoll({
    timeoutMs: 600000,
    now: () => 0,
    checkStatus: () => { calls += 1; return gate.then(() => false); },
    installTimer: (tick) => { const id = nextId++; timers.set(id, tick); return id; },
    clearTimer: (id) => timers.delete(id),
    onSettled: () => {},
  });
  await settle();
  // 第一次还没回来，定时器已经装上：此刻再触发两次，不应再发请求
  for (const tick of [...timers.values()]) tick();
  for (const tick of [...timers.values()]) tick();
  await settle();
  assert.equal(calls, 1, '正在飞的那次没回来之前不应再发请求');
  release();
  await settle();
});

test('超时收尾为失败，并停掉定时器', async () => {
  const timers = new Map();
  let nextId = 1;
  let now = 0;
  const settled = [];
  pollers.runCloudflareAuthPoll({
    timeoutMs: 1000,
    now: () => now,
    checkStatus: async () => false,
    installTimer: (tick) => { const id = nextId++; timers.set(id, tick); return id; },
    clearTimer: (id) => timers.delete(id),
    onSettled: (authorized) => settled.push(authorized),
  });
  await settle();
  now = 1001;
  for (const tick of [...timers.values()]) tick();
  await settle();
  assert.deepEqual(settled, [false]);
  assert.equal(timers.size, 0);
});

test('untilLabel 向下取整：说的剩余时间不会比实际多', () => {
  const now = new Date('2026-10-26T12:00:00Z');
  const at = (minutes) => new Date(now.getTime() + minutes * 60_000);
  assert.equal(lib.untilLabel(at(91), now), '1 小时 31 分钟');
  assert.equal(lib.untilLabel(at(90), now), '1 小时 30 分钟');
  assert.equal(lib.untilLabel(at(60), now), '1 小时');
  assert.equal(lib.untilLabel(at(35 * 60), now), '35 小时');
  assert.equal(lib.untilLabel(at(0.5), now), '不到 1 分钟');
  // 1 小时 31 分不能再显示成「2 小时后」。
  assert.equal(lib.untilLabel(at(49 * 60), now), '2 天');
});

test('resetHint 把向下取整的剩余时间接在「后」前', () => {
  const now = new Date('2026-10-26T12:00:00Z');
  const hint = lib.resetHint(new Date(now.getTime() + 91 * 60_000).toISOString(), now);
  assert.ok(hint && hint.text.includes('1 小时 31 分钟后'), hint && hint.text);
});

test('isOpenCodeGoBaseURL 只匹配 OpenCode Go 的 /zen/go 路径', () => {
  assert.equal(lib.isOpenCodeGoBaseURL('https://opencode.ai/zen/go/v1'), true);
  assert.equal(lib.isOpenCodeGoBaseURL('https://opencode.ai/zen/go'), true);
  assert.equal(lib.isOpenCodeGoBaseURL('https://opencode.ai/zen/v1'), false);
  assert.equal(lib.isOpenCodeGoBaseURL('https://relay.example.com/zen/go/v1'), false);
  assert.equal(lib.isOpenCodeGoBaseURL('not a url'), false);
});

test('count_tokens 本地兜底不显示成透传，也不提供重放', () => {
  assert.equal(lib.actionLabel('count_tokens_stub'), '本地计数');
  const plan = lib.replayPlan({
    id: 1,
    action: 'count_tokens_stub',
    protocolFlow: 'Claude -> Claude',
    path: '/v1/messages/count_tokens',
    requestBody: '{"model":"x","messages":[]}',
  });
  assert.equal(plan, null);
});

test('网关互联成员继承上游卡片的账号标签和连接类型', () => {
  const provider = {
    id: 'peer-member',
    name: 'vps-shouzeMini · WorkBuddy 订阅-陌',
    authType: 'peer',
    peerGrants: {
      upstreamName: 'vps-shouzeMini',
      card: {authType: 'workbuddy', accountLabel: '陌', connected: true},
    },
  };
  assert.equal(lib.providerAccountLabel(provider), '陌');
  assert.equal(lib.peerProviderCardAuthLabel(provider), 'WorkBuddy');
});

// ── Provider 额度面板的轮询调度（usage_poll.ts）────────────────────────────
const MIN = 3 * 60_000;
const pollBase = { fetched: true, lastFinishedAt: 1_000_000, now: 1_000_000 + MIN, active: true, modalOpen: false, pending: false, intervalMs: MIN };

test('额度轮询：到了间隔就发', () => {
  assert.equal(usagePoll.shouldPollUsage(pollBase), 'fetch');
  assert.equal(usagePoll.shouldPollUsage({...pollBase, now: 1_000_000 + MIN + 1}), 'fetch');
});

test('额度轮询：间隔没到不发，在飞不叠发', () => {
  assert.equal(usagePoll.shouldPollUsage({...pollBase, now: 1_000_000 + MIN - 1}), 'skip-not-due');
  assert.equal(usagePoll.shouldPollUsage({...pollBase, pending: true}), 'skip-pending');
});

test('额度轮询：弹窗压着时整轮安静——包括还没有数据的账号', () => {
  // 早先的写法里「没有数据就立刻取」排在可见性判断前面，编辑 Provider 的弹窗
  // 开着时背后的卡片照打厂商额度接口。
  assert.equal(usagePoll.shouldPollUsage({...pollBase, modalOpen: true}), 'skip-modal');
  assert.equal(usagePoll.shouldPollUsage({...pollBase, modalOpen: true, fetched: false, lastFinishedAt: null}), 'skip-modal');
});

test('额度轮询：不在前台不发；没有数据（首次）不等间隔', () => {
  assert.equal(usagePoll.shouldPollUsage({...pollBase, active: false}), 'skip-hidden');
  assert.equal(usagePoll.shouldPollUsage({...pollBase, fetched: false, lastFinishedAt: null}), 'fetch');
  // 弹窗关掉以后，还没有数据的账号下一次跳就取。
  assert.equal(usagePoll.shouldPollUsage({...pollBase, fetched: false, lastFinishedAt: null, modalOpen: false, active: true}), 'fetch');
});

test('额度轮询排期：按上次结案时刻 + 间隔，不因重排白等一格', () => {
  assert.equal(usagePoll.usagePollDelay(1_000_000, null, MIN), 0, '没有数据时立刻排上');
  assert.equal(usagePoll.usagePollDelay(1_000_000, 1_000_000, MIN), MIN);
  // 弹窗期间跳过的一格：定时器重排时已过间隔，下一次跳立刻到期。
  assert.equal(usagePoll.usagePollDelay(1_000_000 + MIN + 5, 1_000_000, MIN), 0);
});

test('额度请求键：路径 + 非空查询，顺序稳定', () => {
  assert.equal(usagePoll.usageRequestKey('/__providers/a/claude-oauth/usage'), '/__providers/a/claude-oauth/usage');
  assert.equal(usagePoll.usageRequestKey('/p', {}), '/p');
  assert.equal(usagePoll.usageRequestKey('/p', {account: 'x', skip: undefined, empty: ''}), '/p?account=x');
  assert.equal(usagePoll.usageRequestKey('/p?x=1', {account: 'x'}), '/p?x=1&account=x');
});

// ── 输入 Provider 列表的排序（usage_poll.ts）──────────────────────────────
test('Provider 排序：首次绘制排一次，之后轮询不再重排，显式刷新才重排', () => {
  assert.equal(usagePoll.providerRankOrder({previous: null, ready: false, force: false}), 'wait');
  assert.equal(usagePoll.providerRankOrder({previous: null, ready: true, force: false}), 'rank');
  // 进过这一页、已经排好：统计每次轮询回来都只是数字变了，顺序保持。
  assert.equal(usagePoll.providerRankOrder({previous: ['a', 'b'], ready: true, force: false}), 'keep');
  // 点「获取模型」：按最新计数再排一次。
  assert.equal(usagePoll.providerRankOrder({previous: ['a', 'b'], ready: true, force: true}), 'rank');
});

test('Provider 卡片今日 Token：只有原值 / 万 / 亿三档', () => {
  assert.equal(lib.formatProviderTokenValue(0), '0');
  assert.equal(lib.formatProviderTokenValue(3001), '3001');
  assert.equal(lib.formatProviderTokenValue(9999), '9999');
  assert.equal(lib.formatProviderTokenValue(10000), '1万');
  assert.equal(lib.formatProviderTokenValue(12345), '1.23万');
  assert.equal(lib.formatProviderTokenValue(12000), '1.2万');
  assert.equal(lib.formatProviderTokenValue(1_000_000), '100万');
  assert.equal(lib.formatProviderTokenValue(100_000_000), '1亿');
  assert.equal(lib.formatProviderTokenValue(121_000_000), '1.21亿');
  assert.equal(lib.formatProviderTokenValue(99_999_999), '1亿');
});

test('Provider 排序：上游总量未知时回退到本机用量，不把未知当成 0', () => {
  // 实测场景：peer WorkBuddy 本机用了 7863 万，但父网关还没下发 todayTokens。
  assert.equal(usagePoll.providerRankTokenTotal(78_633_091, undefined), 78_633_091);
  // 父端全量已下发时优先它；若父端快照暂时落后于本机观测，取较大值避免回落。
  assert.equal(usagePoll.providerRankTokenTotal(78_633_091, 1_200_000_000), 1_200_000_000);
  assert.equal(usagePoll.providerRankTokenTotal(78_633_091, 70_000_000), 78_633_091);
  assert.equal(usagePoll.providerRankTokenTotal(0, 0), 0);
});

test('Provider 排序：按计数降序、同数按名字', () => {
  const counts = {a: 3, b: 10, c: 3};
  const names = {a: '乙', b: '甲', c: '丙'};
  assert.deepEqual(usagePoll.rankProviderIDs(['a', 'b', 'c'], (id) => counts[id] ?? 0, (id) => names[id]), ['b', 'c', 'a']);
  assert.deepEqual(usagePoll.rankProviderIDs([], () => 0, (id) => id), []);
});

// ── 服务器时区的「今日」（lib.tsx）────────────────────────────────────────
test('localDateToRFC3339：给了网关时区就按那个时区补偏移', () => {
  assert.equal(lib.localDateToRFC3339('2026-10-26', false, 'Asia/Shanghai'), '2026-10-26T00:00:00+08:00');
  assert.equal(lib.localDateToRFC3339('2026-10-26', true, 'Asia/Shanghai'), '2026-10-26T23:59:59.999+08:00');
  assert.equal(lib.localDateToRFC3339('2026-10-26', false, 'America/Los_Angeles'), '2026-10-26T00:00:00-07:00');
  assert.equal(lib.localDateToRFC3339('not-a-date', false, 'Asia/Shanghai'), 'not-a-date');
});

test('zoneOffsetMinutesAt：按 IANA 名求偏移，未知时区退回 null', () => {
  assert.equal(lib.zoneOffsetMinutesAt(new Date('2026-01-15T00:00:00Z'), 'Asia/Shanghai'), 480);
  assert.equal(lib.zoneOffsetMinutesAt(new Date('2026-01-15T00:00:00Z'), 'America/Los_Angeles'), -480);
  assert.equal(lib.zoneOffsetMinutesAt(new Date('2026-07-15T00:00:00Z'), 'America/Los_Angeles'), -420);
  assert.equal(lib.zoneOffsetMinutesAt(new Date('2026-07-15T00:00:00Z'), 'Asia/Kolkata'), 330);
  assert.equal(lib.zoneOffsetMinutesAt(new Date('2026-07-15T00:00:00Z'), ''), null);
  assert.equal(lib.zoneOffsetMinutesAt(new Date('2026-07-15T00:00:00Z'), 'Not/AZone'), null);
});

test('serverDayBounds：「今日」取服务器那一天，而不是浏览器那一天', () => {
  // 北京时间 10 月 27 日 09:00，此刻洛杉矶还是 10 月 26 日。
  const now = new Date('2026-10-27T01:00:00Z');
  assert.equal(lib.formatDateInZone(now, 'Asia/Shanghai'), '2026-10-27');
  assert.equal(lib.formatDateInZone(now, 'America/Los_Angeles'), '2026-10-26');
  assert.deepEqual(lib.serverDayBounds(now, 'America/Los_Angeles'), {
    from: '2026-10-26T00:00:00-07:00',
    to: '2026-10-26T23:59:59.999-07:00',
  });
  assert.deepEqual(lib.serverDayBounds(now, 'Asia/Shanghai'), {
    from: '2026-10-27T00:00:00+08:00',
    to: '2026-10-27T23:59:59.999+08:00',
  });
  // 网关不知道自己的时区（老版本）时退回浏览器本地日期。
  assert.equal(lib.formatDateInZone(now, ''), lib.formatLocalISODate(now));
  assert.equal(lib.formatDateInZone(now, 'Not/AZone'), lib.formatLocalISODate(now));
});

// ── 客户端调用示例（lib.tsx buildApiKeyPublicCurl）──────────────────────────
const geminiKey = {id: 'k1', name: 'gem', key: 'sk-x', routeId: 'r1'};
const geminiRoute = {id: 'r1', name: 'g', outputEndpointId: 'e1', providerId: 'p1', outputProtocol: 'gemini', enabled: true};
const geminiEndpoints = [{id: 'e1', name: 'Gemini', protocol: 'gemini', basePath: '/v1beta', listenHost: '127.0.0.1', listenPort: 18093, publicAccessEnabled: false}];

test('Gemini 密钥的示例 curl 用 x-goog-api-key（Google SDK 的认证头），不发 Bearer', () => {
  const out = lib.buildApiKeyPublicCurl(geminiKey, geminiRoute, geminiEndpoints, '', {id: 'p1', name: 'p', protocol: 'gemini', baseUrl: 'https://x', models: [], defaultModel: 'gemini-2.5-pro'});
  assert.ok(out.includes("-H 'x-goog-api-key: sk-x'"), out);
  assert.ok(!out.includes('Authorization'), out);
});

test('Gemini 示例不把 {model} 原样交出去：URL 与请求体都换成模型名', () => {
  const out = lib.buildApiKeyPublicCurl(geminiKey, geminiRoute, geminiEndpoints, '', {id: 'p1', name: 'p', protocol: 'gemini', baseUrl: 'https://x', models: [], defaultModel: 'gemini-2.5-pro'});
  assert.ok(!out.includes('{model}'), out);
  assert.ok(out.includes('/v1beta/models/gemini-2.5-pro:generateContent'), out);
  assert.ok(out.includes('"gemini-2.5-pro"'), out);
  // 模型是示例占位时要明说，别让用户以为写死了就能跑。
  const placeholder = lib.buildApiKeyPublicCurl(geminiKey, geminiRoute, geminiEndpoints, '', undefined);
  assert.ok(!placeholder.includes('{model}'), placeholder);
  assert.ok(placeholder.includes('占位'), placeholder);
});

test('Claude 密钥用 x-api-key，OpenAI 密钥用 Bearer', () => {
  const endpoints = [{id: 'e2', name: 'Claude', protocol: 'claude', basePath: '/anthropic', listenHost: '127.0.0.1', listenPort: 18093, publicAccessEnabled: false}, geminiEndpoints[0]];
  const claudeRoute = {...geminiRoute, outputProtocol: 'claude'};
  const claude = lib.buildApiKeyPublicCurl(geminiKey, claudeRoute, endpoints, '', {id: 'p1', name: 'p', protocol: 'claude', baseUrl: 'https://x'});
  assert.ok(claude.includes("-H 'x-api-key: sk-x'"), claude);
  const openai = lib.buildApiKeyPublicCurl(geminiKey, {...geminiRoute, outputProtocol: 'openai_chat'}, endpoints, '', {id: 'p1', name: 'p', protocol: 'openai_chat', baseUrl: 'https://x', defaultModel: 'gpt-x'});
  assert.ok(openai.includes("-H 'Authorization: Bearer sk-x'"), openai);
});

// ── 登录错误信封（lib.tsx errorMessageFromBody / authRejectionMessage）──────
test('errorMessageFromBody：从控制台错误信封里取人能读的那句话', () => {
  assert.equal(lib.errorMessageFromBody(JSON.stringify({error: {message: 'invalid username or password', type: 'gateway_error'}})), 'invalid username or password');
  assert.equal(lib.errorMessageFromBody(JSON.stringify({error: 'too many attempts'})), 'too many attempts');
  assert.equal(lib.errorMessageFromBody(JSON.stringify({message: '密码至少 8 位'})), '密码至少 8 位');
  assert.equal(lib.errorMessageFromBody('Bad Gateway', '登录失败'), 'Bad Gateway');
  assert.equal(lib.errorMessageFromBody('', '登录失败'), '登录失败');
  assert.equal(lib.errorMessageFromBody('{}', '登录失败'), '登录失败');
});

test('authRejectionMessage：401 不再是原样的 JSON', async () => {
  const body = JSON.stringify({error: {message: 'invalid username or password', type: 'gateway_error'}});
  const response = new Response(body, {status: 401, headers: {'content-type': 'application/json'}});
  const message = await lib.authRejectionMessage(response, '登录失败');
  assert.equal(message, 'invalid username or password');
  assert.ok(!message.includes('{'), message);
  const empty = await lib.authRejectionMessage(new Response('', {status: 403}), '登录失败');
  assert.equal(empty, '登录失败（HTTP 403）');
});

// ── 对话测试的失败提示（lib.tsx chatTestVerdictFromBody / chatTestToastText）──
test('失败应答的错误信封：提示里是那句话，不是 undefined', () => {
  // 普通用户在管理员未授权的路由上点「对话测试」：403 + 错误信封。
  const verdict = lib.chatTestVerdictFromBody(JSON.stringify({error: {message: 'permission denied', type: 'gateway_error'}}), 403);
  assert.equal(verdict.success, false);
  assert.equal(verdict.error, 'permission denied');
  const toast = lib.chatTestToastText(verdict);
  assert.equal(toast, '对话测试未通过：permission denied');
  assert.ok(!toast.includes('undefined'), toast);
});

test('路由测试失败保留模型、真实状态和诊断，不被外层 HTTP 200 覆盖', () => {
  const body = {
    success: false,
    routeId: 'r1',
    providerId: 'p1',
    model: 'deepseek-v4.1-flash',
    status: 429,
    protocolFlow: 'oc -> oc',
    error: '上游频率限制',
    diagnostics: {
      status: 429,
      model: 'deepseek-v4.1-flash',
      transportError: 'Post "https://upstream.example/chat/completions": EOF',
      errorMessage: '上游频率限制',
      responseBody: '{"code":6004}',
    },
  };
  const result = lib.routeTestResultFromBody(JSON.stringify(body), 200);
  assert.equal(result.success, false);
  assert.equal(result.status, 429, '内层 429 不能被外层 200 覆盖');
  assert.equal(result.model, 'deepseek-v4.1-flash');
  assert.equal(result.diagnostics.transportError, body.diagnostics.transportError);
  assert.equal(result.diagnostics.responseBody, body.diagnostics.responseBody);
});

test('错误信封没有诊断时保留原始 JSON，诊断区仍看得到内容', () => {
  const text = JSON.stringify({error: {message: 'permission denied'}});
  const result = lib.routeTestResultFromBody(text, 403);
  assert.equal(result.success, false);
  assert.equal(result.status, 403);
  assert.equal(result.error, 'permission denied');
  assert.equal(result.preview, text);
});

test('正常应答按 success 判定，成功提示带模型侧状态码', () => {
  const ok = lib.chatTestVerdictFromBody(JSON.stringify({success: true, status: 200, routeId: 'r1', error: ''}), 200);
  assert.equal(ok.success, true);
  assert.equal(lib.chatTestToastText(ok), '对话测试成功：HTTP 200');
  const failed = lib.chatTestVerdictFromBody(JSON.stringify({success: false, status: 502, error: 'upstream exploded'}), 502);
  assert.equal(lib.chatTestToastText(failed), '对话测试未通过：upstream exploded');
});

test('解析不了的应答退回状态码，同样不出现 undefined', () => {
  const plain = lib.chatTestVerdictFromBody('<html>Bad Gateway</html>', 502);
  assert.ok(lib.chatTestToastText(plain).includes('502'), lib.chatTestToastText(plain));
  const empty = lib.chatTestVerdictFromBody('', 401);
  assert.equal(lib.chatTestToastText(empty), '对话测试未通过：HTTP 401');
  const emptyEnvelope = lib.chatTestVerdictFromBody('{}', 500);
  assert.equal(lib.chatTestToastText(emptyEnvelope), '对话测试未通过：HTTP 500');
});

test('轮询驱动：检查抛错时继续轮询，不会卡在「等待授权」', async () => {
  let timerInstalled = 0;
  let calls = 0;
  let settledWith = null;
  const poll = pollers.runCloudflareAuthPoll({
    timeoutMs: 600000,
    now: () => 0,
    checkStatus: () => {
      calls += 1;
      return calls === 1 ? Promise.reject(new Error('network down')) : Promise.resolve(false);
    },
    installTimer: () => {
      timerInstalled += 1;
      return timerInstalled;
    },
    clearTimer: () => {},
    onSettled: (authorized) => {
      settledWith = authorized;
    },
  });
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(timerInstalled, 1, '一次检查抛错后仍要装上定时器（否则停在等待授权）');
  assert.equal(settledWith, null, '抛错不能当作授权成功或失败');
  poll.stop();
});

// 「设为首选」是交换，不是删除：只改 routeId 时后端会把新首选从备选里剔掉、
// 旧首选又不补回来，于是每点一次节点就少一个（R39 用户报告）。
test('promoteApiKeyProvider：首选与备选交换，位次守恒，其余顺序不变', () => {
  const swap = lib.promoteApiKeyProvider(
    'b',
    {providerIds: ['b', 'c', 'd'], modelOverrides: {b: 'm-b', d: 'm-d'}},
    'a',
  );
  assert.equal(swap.providerId, 'b', '被提升的 Provider 成为首选');
  assert.equal(swap.modelOverride, 'm-b', '新首选接住它原来的备选固定模型');
  assert.deepEqual(swap.fallbackProviderIds, ['a', 'c', 'd'], '旧首选回到被提升者原来的位次，节点总数不变');
  assert.deepEqual(swap.fallbackModelOverrides, {d: 'm-d'}, '新首选的备选固定模型不再留在备选里');
});

test('promoteApiKeyProvider：旧首选带着自己的固定模型进入备选', () => {
  const swap = lib.promoteApiKeyProvider(
    'b',
    {providerIds: ['b', 'c'], modelOverrides: {a: 'm-a', b: 'm-b'}},
    'a',
  );
  assert.deepEqual(swap.fallbackProviderIds, ['a', 'c']);
  assert.equal(swap.modelOverride, 'm-b', '新首选保留备选模型覆盖');
  assert.equal(swap.fallbackModelOverrides.a, 'm-a', '旧首选锁定的模型要跟着它搬进备选条目');
  assert.equal(swap.fallbackModelOverrides.b, undefined, '新首选的固定模型交给首选侧');
});

test('promoteApiKeyProvider：首选模型与备选模型双向搬运，不会一起清空', () => {
  const swap = lib.promoteApiKeyProvider(
    'b',
    {providerIds: ['b', 'c'], modelOverrides: {b: 'm-b'}},
    'a',
    'm-a',
  );
  assert.equal(swap.providerId, 'b');
  assert.equal(swap.modelOverride, 'm-b');
  assert.deepEqual(swap.fallbackProviderIds, ['a', 'c']);
  assert.deepEqual(swap.fallbackModelOverrides, {a: 'm-a'});
});

test('promoteApiKeyProvider：没有旧首选时只移除自己，不凭空塞节点', () => {
  const swap = lib.promoteApiKeyProvider('b', {providerIds: ['b', 'c'], modelOverrides: {}}, '');
  assert.deepEqual(swap.fallbackProviderIds, ['c']);
  assert.deepEqual(swap.fallbackModelOverrides, {});
});

test('promoteApiKeyProvider：不是备选就原样交回，别拆掉别人的链', () => {
  const swap = lib.promoteApiKeyProvider('z', {providerIds: ['b', 'c'], modelOverrides: {c: 'm'}}, 'a');
  assert.equal(swap.providerId, 'z');
  assert.deepEqual(swap.fallbackProviderIds, ['b', 'c']);
  assert.deepEqual(swap.fallbackModelOverrides, {c: 'm'});
});

// 双栏选择器的列表操作（R39 用户报告「配置备选界面很难用」后的重做）。
test('fallbackAdd：追加到链尾，同一 Provider 允许重复成不同 pN 行', () => {
  assert.deepEqual(lib.fallbackAdd(['a'], ['b', 'c']), ['a', 'b', 'c'], '新加的一律排在末尾，不改已有位次');
  assert.deepEqual(lib.fallbackAdd(['a', 'b'], ['b', 'c']), ['a', 'b', 'b', 'c'], '同一 Provider 可重复加入');
  assert.deepEqual(lib.fallbackAdd(['a'], []), ['a']);
  assert.deepEqual(lib.fallbackAdd([], ['x', 'x', '']), ['x', 'x'], '只挡空 id；重复行保留');
});

test('重复 Provider 的每行模型按行号搬运，不按 Provider ID 覆盖', () => {
  assert.deepEqual(
    lib.reconcileFallbackModels(['shared', 'other', 'shared'], ['shared', 'shared', 'other'], ['m1', 'm2', 'm3']),
    ['m1', 'm3', 'm2'],
    '同一 Provider 的第 N 次出现继续带自己的模型',
  );
  const moved = lib.moveFallbackRow(['a', 'b', 'b'], ['ma', 'mb1', 'mb2'], 2, 0, false);
  assert.deepEqual(moved.ids, ['b', 'a', 'b']);
  assert.deepEqual(moved.models, ['mb2', 'ma', 'mb1']);
  const pruned = lib.pruneFallbackRows(['a', 'gone', 'b'], ['ma', 'mx', 'mb'], new Set(['a', 'b']));
  assert.deepEqual(pruned, {ids: ['a', 'b'], models: ['ma', 'mb']});
});

test('promoteApiKeyProviderAt：同一 Provider 的 p2 也能提升并交换模型', () => {
  const swap = lib.promoteApiKeyProviderAt(
    0,
    {providerIds: ['shared', 'shared'], models: ['subq-model', 'other-model']},
    'shared',
    'deepseek-model',
  );
  assert.equal(swap.providerId, 'shared');
  assert.equal(swap.modelOverride, 'subq-model');
  assert.deepEqual(swap.fallbackProviderIds, ['shared', 'shared']);
  assert.deepEqual(swap.fallbackModels, ['deepseek-model', 'other-model']);
});

test('promoteApiKeyProviderAt：按行提升重复 Provider，不拿错模型', () => {
  const swap = lib.promoteApiKeyProviderAt(
    2,
    {providerIds: ['shared', 'other', 'shared'], models: ['m-second', 'm-other', 'm-third']},
    'shared',
    'm-first',
  );
  assert.equal(swap.providerId, 'shared');
  assert.equal(swap.modelOverride, 'm-third', '提升的是第三行，不能被第一行同名 Provider 干扰');
  assert.deepEqual(swap.fallbackProviderIds, ['shared', 'other', 'shared']);
  assert.deepEqual(swap.fallbackModels, ['m-second', 'm-other', 'm-first']);
});

test('fallbackRemove：批量移除，其余顺序不变', () => {
  assert.deepEqual(lib.fallbackRemove(['a', 'b', 'c', 'd'], ['b', 'd']), ['a', 'c']);
  assert.deepEqual(lib.fallbackRemove(['a'], ['z']), ['a'], '不在链上的 id 不影响结果');
  const ids = ['a', 'b'];
  assert.equal(lib.fallbackRemove(ids, []), ids, '没有要移除的直接返回原引用，调用方可据此跳过保存');
});

test('fallbackMove：上移/下移与拖到指定行前后', () => {
  assert.deepEqual(lib.fallbackMove(['a', 'b', 'c'], 'c', 'a', false), ['c', 'a', 'b'], '拖到首行之前');
  assert.deepEqual(lib.fallbackMove(['a', 'b', 'c'], 'a', 'c', true), ['b', 'c', 'a'], '拖到末行之后');
  assert.deepEqual(lib.fallbackMove(['a', 'b', 'c'], 'b', 'c', true), ['a', 'c', 'b'], '下移一位');
  const ids = ['a', 'b', 'c'];
  assert.equal(lib.fallbackMove(ids, 'a', 'b', false), ids, '位置没变返回原引用，避免无谓保存');
  assert.equal(lib.fallbackMove(ids, 'z', 'a', false), ids, '不在链上的拖动一律忽略');
});

test('providerMatchesQuery：空格分词按 AND 收窄，账号也能搜到', () => {
  const provider = {
    id: 'prov-1', name: 'Qoder CN 账号-dengmluan', protocol: 'openai_chat', authType: 'qoder_cn',
    qoderPat: {accountLabel: '邓丽霞', email: 'deng@example.com'},
  };
  assert.equal(lib.providerMatchesQuery(provider, ''), true);
  assert.equal(lib.providerMatchesQuery(provider, 'qoder'), true, '名字命中');
  assert.equal(lib.providerMatchesQuery(provider, '邓丽霞'), true, '账号命中');
  assert.equal(lib.providerMatchesQuery(provider, 'qoder 邓丽霞'), true, '多个词按 AND 收窄');
  assert.equal(lib.providerMatchesQuery(provider, 'qoder workbuddy'), false, '任一词不命中就过滤掉');
});

test('WorkBuddy 同名账号用手机号区分，选择器第二行优先展示手机号', () => {
  const base = {
    protocol: 'openai_chat', authType: 'workbuddy', baseUrl: 'https://copilot.tencent.com/v2',
    workbuddyOAuth: {connected: true, accountLabel: 'herui', phone: '180****3664'},
  };
  const first = {...base, id: 'wb-1', name: 'WorkBuddy 订阅-herui'};
  const second = {...base, id: 'wb-2', name: 'WorkBuddy 订阅-herui', workbuddyOAuth: {...base.workbuddyOAuth, phone: '139****1111'}};
  assert.equal(lib.providerAccountPhone(first), '180****3664');
  assert.equal(lib.providerAccountDetail(first), '180****3664');
  assert.equal(lib.providerAccountPhone({...first, workbuddyOAuth: {...base.workbuddyOAuth, phone: '18012343664'}}), '180****3664');
  assert.notEqual(lib.providerDisplayLabel(first), lib.providerDisplayLabel(second));
  assert.equal(lib.providerMatchesQuery(first, '180****3664'), true);
  assert.equal(lib.providerMatchesQuery(first, '共享组', '共享组'), true);
  // 父网关下发的继承卡片同样保留手机号，子端不用重新登录才能认出账号。
  const peer = {id: 'peer-wb', name: 'vps1 · WorkBuddy 订阅-herui', authType: 'peer', protocol: 'openai_chat', peerGrants: {upstreamName: 'vps1', card: {accountLabel: 'herui', phone: '137****2222'}}};
  assert.equal(lib.providerAccountDetail(peer), '137****2222');
  assert.equal(lib.providerDisplayLabel(peer), 'vps1 · WorkBuddy 订阅-herui · 137****2222');
});

test('管理员 Provider 分组优先于品牌，分组勾选保持原选择顺序', () => {
  const groups = [{id: 'shared', name: '共享组', position: 0}];
  const provider = {id: 'wb-1', name: 'WorkBuddy 订阅-herui', groupId: 'shared', authType: 'workbuddy', protocol: 'openai_chat'};
  assert.deepEqual(lib.providerSelectionGroup(provider, groups), {id: 'shared', key: 'provider-group:shared', title: '共享组'});
  assert.equal(lib.providerSelectionGroup(provider, []), null);
  assert.deepEqual(lib.selectionToggleGroup(['b'], ['a', 'b', 'c'], true), ['b', 'a', 'c']);
  assert.deepEqual(lib.selectionToggleGroup(['b', 'a', 'c'], ['a', 'c'], false), ['b']);
});

test('上游网关成员行：按所属上游分组，行内只写成员自己的名字', () => {
  const deepseek = {
    id: 'sub-gw-ds', name: 'vps1 · DeepSeek Chat', protocol: 'openai_chat', authType: 'peer',
    baseUrl: 'https://parent.example',
    peerGrants: {grantedProviderIds: ['ds'], upstreamKey: 'gw_parent|https://parent.example', upstreamName: 'vps1', grantedProviderId: 'ds'},
  };
  const qwen = {
    id: 'sub-gw-qw', name: 'vps1 · Qwen Max', protocol: 'openai_chat', authType: 'peer',
    baseUrl: 'https://parent.example',
    peerGrants: {grantedProviderIds: ['ds'], upstreamKey: 'gw_parent|https://parent.example', upstreamName: 'vps1', grantedProviderId: 'qw'},
  };
  // 同一次注册落下来的多条成员行共用一个组：标题是上游名，不是成员名。
  assert.equal(lib.providerGroupLabel(deepseek), lib.providerGroupLabel(qwen));
  assert.equal(lib.peerUpstreamName(deepseek), 'vps1');
  assert.equal(lib.peerProviderMemberName(deepseek), 'DeepSeek Chat', '名字里的上游前缀在分组内是重复信息');
  // 账号位：认人用成员名，不是那条对整组都一样的上游名。
  assert.equal(lib.providerAccountLabel(deepseek), 'vps1');
  assert.equal(lib.providerShortLabel(deepseek), 'DeepSeek Chat');
  assert.equal(lib.providerDisplayLabel(deepseek), 'vps1 · DeepSeek Chat', '完整署名不再重复上游名');
  assert.deepEqual(lib.providerUsageParts('sub-gw-ds', [deepseek, qwen]), {label: 'DeepSeek Chat', sub: 'vps1'});

  // 升级前的老记录：没有 upstreamKey / upstreamName，各自成组，名字原样保留。
  const legacy = {id: 'peer-old', name: '老上游', protocol: 'openai_chat', authType: 'peer', baseUrl: 'https://old.example'};
  assert.equal(lib.peerUpstreamName(legacy), '老上游');
  assert.equal(lib.peerProviderMemberName(legacy), '老上游');
  assert.equal(lib.providerGroupLabel(legacy), lib.providerGroupLabel(legacy), '同一行永远落在同一组');
  assert.notEqual(lib.providerGroupLabel(legacy), lib.providerGroupLabel(deepseek));
});

test('retargetSelfRegisterBaseURL：占位地址跟着协议走，真实隧道地址一个字不动', () => {
  // 还没被脚本注册过：占位主机的地址要跟着协议换成对应的路径，
  // 否则表单会带着一个跟协议对不上的占位值提交。
  assert.equal(
    lib.retargetSelfRegisterBaseURL('https://pending-self-registration.example/v1/chat/completions', 'claude'),
    'https://pending-self-registration.example/v1/messages',
  );
  assert.equal(
    lib.retargetSelfRegisterBaseURL('https://pending-self-registration.example/v1/messages', 'openai_responses'),
    'https://pending-self-registration.example/v1/responses',
  );
  // 脚本已经回填过真实地址：改协议只是改网关对上游的预期，地址原样保留
  // （真路径要等对方脚本下次注册时自己声明，这里拼一个只会把能用的地址改坏）。
  const registered = 'https://quiet-river-1234.trycloudflare.com/v1/messages';
  assert.equal(lib.retargetSelfRegisterBaseURL(registered, 'openai_chat'), registered);
  // 克隆出来的空值：给新协议的占位地址。
  assert.equal(
    lib.retargetSelfRegisterBaseURL('', 'claude'),
    'https://pending-self-registration.example/v1/messages',
  );
  // 解析不出主机的脏值按占位处理，不把脏值当真实地址留住。
  assert.equal(
    lib.retargetSelfRegisterBaseURL('not a url', 'claude'),
    'https://pending-self-registration.example/v1/messages',
  );
});

test('buildSelfRegistrationPrompt：以控制台选中的协议为主，不再让脚本四选一', () => {
  const provider = {id: 'prov-sr', name: '内网穿透自助注册-x', protocol: 'claude'};
  const text = lib.buildSelfRegistrationPrompt(provider, 'sr_token', 'https://gw.example.com');
  assert.ok(text.includes('POST /v1/messages'), '主协议路径要出现');
  // 别的协议只能出现在「手上已有现成实现」的备选清单里，主协议段落必须只讲 Claude。
  const primary = text.slice(0, text.indexOf('接口路径'));
  assert.ok(!primary.includes('openai_chat'), '主协议段不该提别的协议');
  assert.ok(text.includes('protocol="openai_chat"'), '其它协议作为备选列出，但注明要回控制台改协议');
  assert.ok(text.includes('x-api-key: <SHARED_SECRET>'), 'Claude 的鉴权头要按惯例推导');
  assert.ok(text.includes('"protocol": "claude"'), '注册示例带上控制台选的那个协议');
  assert.ok(text.includes('原样透传'), '要说明网关不做协议转换');

  const chat = lib.buildSelfRegistrationPrompt({...provider, protocol: 'openai_chat'}, '', 'https://gw.example.com');
  assert.ok(chat.includes('POST /v1/chat/completions'));
  assert.ok(chat.includes('Authorization: Bearer <SHARED_SECRET>'));
  assert.ok(chat.includes('生成注册令牌'), '没有原始令牌时用占位提示，不编一个');
});

test('Claude Code 一键接入：默认模型按调度模式选择，四个档位与子 agent 全部跟随', () => {
  const env = lib.buildClaudeCodeSwitcherEnv({baseURL: 'https://gw.example.com/anthropic', token: 'sk-gw-x'});
  assert.equal(env.ANTHROPIC_MODEL, 'default[1m]', '默认要 1M 变体（客户端按 1M 算窗口）');
  // 内置子 agent 的模型是硬编码的（claude-code-guide→haiku、statusline-setup→sonnet），
  // 只钉 ANTHROPIC_MODEL 它们仍会带着 haiku/sonnet 打上来。
  for (const tier of ['ANTHROPIC_DEFAULT_OPUS_MODEL', 'ANTHROPIC_DEFAULT_SONNET_MODEL', 'ANTHROPIC_DEFAULT_FABLE_MODEL']) {
    assert.equal(env[tier], 'default[1m]', `${tier} 必须一起钉死`);
  }
  assert.equal(env.ANTHROPIC_DEFAULT_HAIKU_MODEL, 'default', 'haiku 档不带 1M：只做摘要分类');
  assert.equal(env.ANTHROPIC_SMALL_FAST_MODEL, 'default');
  assert.equal(env.CLAUDE_CODE_SUBAGENT_MODEL, 'default', '自定义子 agent 也要跟随');
  assert.equal(env.ANTHROPIC_BASE_URL, 'https://gw.example.com/anthropic');
  assert.equal(env.ANTHROPIC_AUTH_TOKEN, 'sk-gw-x');

  // 关掉 1M 时所有档位都退回不带后缀的 default。
  const plain = lib.buildClaudeCodeSwitcherEnv({baseURL: 'https://x/anthropic', token: 't', oneMillionContext: false});
  assert.equal(plain.ANTHROPIC_MODEL, 'default');
  assert.equal(plain.ANTHROPIC_DEFAULT_OPUS_MODEL, 'default');

  const indexed = lib.buildClaudeCodeSwitcherConfig(
    {id: 'k-indexed', name: 'k-indexed', key: 'sk-gw-x', enabled: true, scheduleMode: 'provider_index'},
    [{id: 'e2', name: 'Claude', protocol: 'claude', basePath: '/anthropic', listenHost: '127.0.0.1', listenPort: 18093, publicAccessEnabled: false}],
    '',
  );
  const indexedEnv = JSON.parse(indexed).env;
  assert.equal(indexedEnv.ANTHROPIC_MODEL, 'p1[1m]', 'provider_index 默认第一行，和 Codex 对齐');
  assert.equal(indexedEnv.ANTHROPIC_DEFAULT_OPUS_MODEL, 'p1[1m]');
  assert.equal(indexedEnv.ANTHROPIC_DEFAULT_HAIKU_MODEL, 'p1', '短任务档位去掉 1M 标记');
  assert.equal(indexedEnv.CLAUDE_CODE_SUBAGENT_MODEL, 'p1');
});

test('Claude Code 一键接入脚本：只动 env、先备份、不覆盖用户自己选的 model', () => {
  const key = {id: 'k1', name: 'k', key: 'sk-gw-x', enabled: true};
  const endpoints = [{id: 'e2', name: 'Claude', protocol: 'claude', basePath: '/anthropic', listenHost: '127.0.0.1', listenPort: 18093, publicAccessEnabled: false}];

  const text = lib.buildClaudeCodeSwitcherConfig(key, endpoints, '');
  const parsed = JSON.parse(text);
  assert.equal(parsed.env.ANTHROPIC_MODEL, 'default[1m]');
  assert.equal(parsed.model, 'default[1m]', '顶层 model 同步，/config 里显示的就是它');

  const script = lib.buildClaudeCodeSwitcherScript(key, endpoints, '');
  assert.ok(script.includes('.claude" / "settings.json'), script);
  assert.ok(script.includes('_backup(FILE)'), '必须先备份');
  assert.ok(script.includes('setdefault("model"'), '用户自己在 /config 里选的模型不能被覆盖');
  assert.ok(script.includes('重开一次'), '要提示 env 只在启动时读取');
  const b64 = script.match(/_b64\("([A-Za-z0-9+/=]+)"\)/);
  assert.ok(b64, '配置正文要 base64 内嵌，避免引号坑');
  const embedded = JSON.parse(Buffer.from(b64[1], 'base64').toString('utf8'));
  assert.equal(embedded.env.CLAUDE_CODE_SUBAGENT_MODEL, 'default');
});

test('写进本机配置的网关地址：回环 http 或公网 https，绝不写内网 http', () => {
  // 两个理由叠在一起：
  //   1. 本机配置指向的是跑网关的这台机器，网卡 IP 会随 Wi-Fi 切换 / DHCP 续租
  //      而变，写死进去过几天就不通了；127.0.0.1 永远通。
  //   2. Desktop 的 3p 托管配置校验是 "must use https (or http on loopback)"，
  //      写内网 http 进去不会当场报错，它会在启动时丢掉整条配置并说
  //      「Couldn't load your organization's model list」。
  const lan = [{id: 'e1', protocol: 'openai_chat', basePath: '/v1', listenHost: '192.168.1.10', listenPort: 18093}];
  assert.equal(lib.localAgentGatewayRoot(lan, ''), 'http://127.0.0.1:18093', '没有公网地址时退回回环，不能写内网 IP');

  const loopback = [{id: 'e1', protocol: 'openai_chat', basePath: '/v1', listenHost: '127.0.0.1', listenPort: 18093}];
  assert.equal(lib.localAgentGatewayRoot(loopback, ''), 'http://127.0.0.1:18093');

  // 公网 https 优先。
  assert.equal(lib.localAgentGatewayRoot(lan, 'https://gw.example.com'), 'https://gw.example.com');
  assert.equal(lib.localAgentGatewayRoot(lan, 'https://gw.example.com/'), 'https://gw.example.com', '去掉尾部斜杠');

  // 公网但只有 http：Desktop 不接受，仍退回回环，而不是把一个会被拒的地址写进去。
  assert.equal(lib.localAgentGatewayRoot(lan, 'http://gw.example.com'), 'http://127.0.0.1:18093');
});

// 运维手动设的上下文窗口是「对外宣称的窗口」：模型页的数字、1M 标签、长上下文
// 筛选和跨账号合并都得按它走。按自动值（contextLength）判的话，一个手动标成
// 1M、底下的自动值还是 128K 的模型在界面上完全看不出被设过，Claude Desktop
// 那边却已经按 1M 列出了它。
test('declaredModelWindow: 设过手动窗口就以它为准', () => {
  const plain = {id: 'm1', providerId: 'p1', protocol: 'openai_chat', contextLength: 128000, inMenu: true};
  assert.equal(lib.declaredModelWindow(plain), 128000);
  assert.equal(lib.modelContextLabel(plain), '', '128K 不该出 1M 标签');

  const pinned = {...plain, contextOverride: 1000000};
  assert.equal(lib.declaredModelWindow(pinned), 1000000, '手动值压过自动值');
  assert.equal(lib.modelContextLabel(pinned), '1M', '手动标成 1M 就要出 1M 标签');

  // 名字里已经写了 M 的不再重复标（沿用既有规则）。
  assert.equal(lib.modelContextLabel({...pinned, id: 'gpt-5.5-1m'}), '');
  // 清空手动值后回到自动值。
  assert.equal(lib.declaredModelWindow({...pinned, contextOverride: 0}), 128000);
});

test('mergeModelsAcrossAccounts: 同名模型按宣称窗口取大的那个', () => {
  const models = [
    // 先出现的这个自动值是 128K，但运维手动把它标成了 1M。
    {id: 'm1', providerId: 'p1', protocol: 'openai_chat', contextLength: 128000, contextOverride: 1000000, inMenu: true},
    {id: 'm1', providerId: 'p2', protocol: 'openai_chat', contextLength: 200000, inMenu: true},
  ];
  const providers = new Map([
    ['p1', {id: 'p1', name: 'P1'}],
    ['p2', {id: 'p2', name: 'P2'}],
  ]);
  const merged = modelMerge.mergeModelsAcrossAccounts(models, providers);
  assert.equal(merged.length, 1);
  assert.equal(lib.declaredModelWindow(merged[0]), 1000000, '手动设的 1M 不能被 200K 的账号盖掉');
  assert.equal(merged[0].providers.length, 2);

  // 后出现的账号窗口更大：整组值一起搬过去，不能只搬 contextLength 而
  // 把 contextOverride 留在原地（那会变成「自动值 1M、手动值 128K」）。
  const swapped = modelMerge.mergeModelsAcrossAccounts(
    [
      {id: 'm2', providerId: 'p1', protocol: 'openai_chat', contextLength: 128000, contextOverride: 200000, inMenu: true},
      {id: 'm2', providerId: 'p2', protocol: 'openai_chat', contextLength: 900000, inMenu: true},
    ],
    providers,
  );
  assert.equal(swapped.length, 1);
  assert.equal(swapped[0].contextLength, 900000);
  assert.equal(swapped[0].contextOverride, 0, '换过来的账号没有手动值，不能留着上一个的');

  const mergedOut = modelMerge.mergeModelsAcrossAccounts(
    [
      {id: 'm3', providerId: 'p1', protocol: 'openai_chat', contextLength: 200000, maxOutputTokens: 32000, maxOutputTokensOverride: 16384, inMenu: true},
      {id: 'm3', providerId: 'p2', protocol: 'openai_chat', contextLength: 200000, maxOutputTokens: 64000, inMenu: true},
    ],
    providers,
  );
  assert.equal(lib.declaredModelMaxOutputTokens(mergedOut[0]), 64000);
  assert.equal(mergedOut[0].maxOutputTokensOverride, 0);
  assert.equal(lib.openCodeModelLimit('m3', {models: [{id: 'm3', contextLength: 1000000, maxOutputTokens: 32000, maxOutputTokensOverride: 24576}]}).output, 24576);
});

test('Codex 模型目录：固定列出 default 与 default[1m]，普通 272K、1M 变体 1M', () => {
  const key = {
    name: 'k', key: 'sk-gw-x',
    modelOverride: 'deepseek-v4.1-flash',
    thinkingDepthOverride: 'high',
  };
  const provider = {
    id: 'p1', name: 'P1',
    models: [{id: 'deepseek-v4.1-flash', providerId: 'p1', protocol: 'openai_responses', contextLength: 128000, inMenu: true}],
  };
  const catalog = JSON.parse(lib.buildApiKeyCodexModelCatalogJSON(key, provider));
  const bySlug = Object.fromEntries(catalog.models.map((m) => [m.slug, m]));

  // 两个固定别名必须排在最前（priority 最小），客户端菜单才好认。
  assert.ok(bySlug['default'], '缺少 default 别名');
  assert.ok(bySlug['default[1m]'], '缺少 default[1m] 别名');
  assert.equal(bySlug['default'].priority, 0);
  assert.equal(bySlug['default[1m]'].priority, 1);

  // 窗口：default 普通，default[1m] 必须真的是 1M，否则 Codex 会按普通窗口
  // 提前压缩上下文，「用 1M」就成了一句空话。
  assert.equal(bySlug['default'].context_window, 272000);
  assert.equal(bySlug['default'].max_context_window, 272000);
  assert.equal(bySlug['default[1m]'].context_window, 1000000);
  assert.equal(bySlug['default[1m]'].max_context_window, 1000000);

  // 真实模型仍在目录里，且窗口跟着声明值走。
  assert.equal(bySlug['deepseek-v4.1-flash'].context_window, 128000);

  // 非 provider_index 模式可能沿 Provider 链故障转移，子 agent 必须走 v1 明文委派。
  catalog.models.forEach((model) => {
    assert.equal(model.multi_agent_version, 'v1', `${model.slug} 应为 v1`);
  });
});

test('Codex 模型目录：先列 1M 六行再列 4M 六行，序号绑定菜单仅显示这两组', () => {
  const key = {
    name: 'k', key: 'sk-gw-x', modelOverride: 'm1', scheduleMode: 'provider_index',
    modelAliases: {p2: 'm1', 'P3[4M]': 'm1', 'p7[4m]': 'm1'},
    fallbackProviderIds: ['shared', 'shared', 'b', 'c', 'd', 'e'],
    fallbackModels: ['m2', 'm3', 'm4', 'm5', 'm6', 'm7'],
  };
  const provider = {id: 'shared', name: 'Shared', models: []};
  const catalog = JSON.parse(lib.buildApiKeyCodexModelCatalogJSON(key, provider));
  const expected = ['p1[1m]', 'p2[1m]', 'p3[1m]', 'p4[1m]', 'p5[1m]', 'p6[1m]',
    'p1[4m]', 'p2[4m]', 'p3[4m]', 'p4[4m]', 'p5[4m]', 'p6[4m]'];
  const menu = catalog.models.filter((model) => model.visibility === 'list');
  assert.deepEqual(menu.map((model) => model.slug), expected);
  assert.deepEqual(menu.map((model) => model.display_name), expected);
  menu.forEach((model, index) => {
    const window = index < 6 ? 1_000_000 : 4_000_000;
    assert.equal(model.priority, index);
    assert.equal(model.context_window, window);
    assert.equal(model.max_context_window, window);
    assert.equal(model.multi_agent_version, 'v2', `${model.slug} 应使用 v2`);
  });
  assert.ok(!catalog.models.some((model) => /^p\d+$/.test(model.slug)), '旧裸行号不应写回新目录');
  assert.equal(catalog.models.find((model) => model.slug === 'default[1m]').visibility, 'hide');
  assert.equal(catalog.models.find((model) => model.slug === 'm1').visibility, 'hide');
  assert.equal(catalog.models.find((model) => model.slug === 'default[1m]').multi_agent_version, 'v2');
  assert.equal(catalog.models.find((model) => model.slug === 'm1').multi_agent_version, 'v1');

  const normal = JSON.parse(lib.buildApiKeyCodexModelCatalogJSON({...key, scheduleMode: 'rotate'}, provider));
  assert.deepEqual(normal.models.filter((model) => /^p\d/.test(model.slug)).map((model) => model.slug), expected);
  assert.equal(normal.models.find((model) => model.slug === 'default[1m]').visibility, 'list');
  normal.models.forEach((model) => {
    assert.equal(model.multi_agent_version, 'v1', `${model.slug} 在 rotate 下应为 v1`);
  });

  // 即使当前只有 1 或 2 行，仍固定发布完整的 12 项，不按链路行数截断。
  const twoRows = JSON.parse(lib.buildApiKeyCodexModelCatalogJSON({
    name: 'k', key: 'sk-gw-x', modelOverride: 'm1', scheduleMode: 'provider_index',
    fallbackProviderIds: ['b'],
  }, provider));
  assert.deepEqual(twoRows.models.filter((model) => model.visibility === 'list').map((model) => model.slug), expected);
  twoRows.models.filter((model) => /^p\d\[/.test(model.slug)).forEach((model) => {
    assert.equal(model.multi_agent_version, 'v2', `${model.slug} 应使用 v2`);
  });
});

test('SubQ：模型目录保留真实 4,194,304 窗口，手动覆盖仍优先', () => {
  const id = 'subq-savant-1.4-free';
  const key = {name: 'k', key: 'sk-gw-x', modelOverride: id, scheduleMode: 'provider_index'};
  assert.equal(lib.openCodeModelLimit(id).context, 4_194_304);
  const extra = lib.buildApiKeyClientConfigExtras('codex', key)[0];
  const {models} = JSON.parse(extra.content);
  assert.equal(models.find((model) => model.slug === id).context_window, 4_194_304);
  assert.equal(lib.openCodeModelLimit(id, {models: [{id, contextLength: 4_194_304, contextOverride: 4_000_000}]}).context, 4_000_000);
});

test('Codex 目录：gpt-* 没有声明窗口时按 272K，而不是只覆盖 gpt-5.x', () => {
  assert.equal(lib.openCodeModelLimit('gpt-4o', undefined).context, 272000);
  assert.equal(lib.openCodeModelLimit('relay/gpt-5.2', undefined).context, 272000);
  assert.equal(lib.openCodeModelLimit('gpt-5.5', undefined).context, 272000, '只有实际声明值才抬到更大的窗口');
});

test('Codex 模型目录：手填的 contextOverride 压过上游报的窗口', () => {
  const key = {name: 'k', key: 'sk-gw-x', modelOverride: 'm1'};
  const provider = {
    id: 'p1', name: 'P1',
    models: [{id: 'm1', providerId: 'p1', protocol: 'openai_responses', contextLength: 128000, contextOverride: 1000000, inMenu: true}],
  };
  const catalog = JSON.parse(lib.buildApiKeyCodexModelCatalogJSON(key, provider));
  const entry = catalog.models.find((m) => m.slug === 'm1');
  assert.equal(entry.context_window, 1000000, '运维手填的 1M 必须生效');
});

test('Codex 配置：model 固定写 default[1m]，换模型不用重写 config.toml', () => {
  const key = {name: 'k', key: 'sk-gw-x', modelOverride: 'some-real-model'};
  const route = {id: 'r1', providerId: 'p1', outputProtocol: 'openai_responses'};
  const text = lib.buildApiKeyCodexConfig(key, route, [], 'https://gw.example.com');
  assert.match(text, /^model = "default\[1m\]"$/m, 'model 必须固定为 default[1m]');
  assert.doesNotMatch(text, /some-real-model/, '不该把真实模型名写进客户端配置');
  assert.match(text, /requires_openai_auth = false/, '凭据走 bearer 时必须写 false');
  const indexed = {...key, scheduleMode: 'provider_index'};
  assert.equal(lib.codexDefaultModel(indexed), 'p1[1m]');
  assert.match(lib.buildApiKeyCodexConfig(indexed, route, [], 'https://gw.example.com'), /^model = "p1\[1m\]"$/m);
});

test('Claude 配置：model 固定写 default[1m]，换模型不用重写 settings.json', () => {
  const key = {name: 'k', key: 'sk-gw-x', modelOverride: 'some-real-model'};
  const route = {id: 'r1', providerId: 'p1', outputProtocol: 'claude'};
  const text = lib.buildApiKeyClaudeConfig(key, route, [], 'https://gw.example.com');
  const parsed = JSON.parse(text);
  assert.equal(parsed.model, 'default[1m]');
  assert.equal(parsed.env.ANTHROPIC_MODEL, 'default[1m]');
  assert.doesNotMatch(text, /some-real-model/, '不该把真实模型名写进客户端配置');
  const indexed = {...key, scheduleMode: 'provider_index'};
  const indexedText = lib.buildApiKeyClaudeConfig(indexed, route, [], 'https://gw.example.com');
  const indexedParsed = JSON.parse(indexedText);
  assert.equal(indexedParsed.model, 'p1[1m]');
  assert.equal(indexedParsed.env.ANTHROPIC_MODEL, 'p1[1m]');
});

test('API 日志链路：缺元数据不等于直连，egress 身份缺失显示 →?', () => {
  assert.deepEqual(
    lib.trafficLogPeerChain({}),
    {text: '—', title: '这条日志没有留存链路元数据（可能是旧日志，或请求在写入链路信息前中断）；是否直连未知', peered: false},
  );
  const brokenEgress = lib.trafficLogPeerChain({peerDirection: 'egress'});
  assert.equal(brokenEgress.text, '→?');
  assert.equal(brokenEgress.peered, true);
  assert.match(brokenEgress.title, /身份未返回/);
  const unknownIngress = lib.trafficLogPeerChain({peerDirection: 'ingress'});
  assert.equal(unknownIngress.text, '←?');
  assert.equal(unknownIngress.peered, true);
  const realEgress = lib.trafficLogPeerChain({egress: 'gw_b7f1bf7ecae9b451', peerDirection: 'egress'});
  assert.equal(realEgress.text, '→…e9b451');
  assert.equal(realEgress.peered, true);
});

test('Provider 选择：单击切换、Shift 按可见顺序闭区间选择', () => {
  const visible = ['a', 'b', 'c', 'd', 'e'];
  let state = lib.toggleProviderSelection([], visible, 'b', '', false);
  assert.deepEqual(state.selectedIDs, ['b']);
  assert.equal(state.anchorID, 'b');
  state = lib.toggleProviderSelection(state.selectedIDs, visible, 'd', state.anchorID, true);
  assert.deepEqual(state.selectedIDs, ['b', 'c', 'd']);
  assert.equal(state.anchorID, 'b');
  // 反向 Shift 也必须选同一段，不清空之前的选择。
  state = lib.toggleProviderSelection(state.selectedIDs, visible, 'a', state.anchorID, true);
  assert.deepEqual(state.selectedIDs, ['b', 'c', 'd', 'a']);
  // 单击已选项取消；取消后它成为新的锚点。
  state = lib.toggleProviderSelection(state.selectedIDs, visible, 'c', state.anchorID, false);
  assert.deepEqual(state.selectedIDs, ['b', 'd', 'a']);
  assert.equal(state.anchorID, 'c');
});

test('API 日志：原生直通失败后回退转换要有标记', () => {
  const fallback = lib.trafficLogNativeFallback({
    protocolFlow: 'OpenAI Responses -> OpenAI Chat',
    analysis: {attempts: [
      {providerId: 'p', reason: 'native_passthrough_failed', error: 'Post "https://up/v1/responses": EOF', ms: 5125, deferred: true},
      {providerId: 'p', status: 200, reason: 'served', ms: 10775},
    ]},
  });
  assert.equal(fallback.label, '直通失败');
  assert.match(fallback.title, /回退到 Provider 声明协议/);
  assert.match(fallback.title, /EOF/);
  assert.match(fallback.title, /5125ms/);
  assert.equal(lib.trafficLogNativeFallback({
    protocolFlow: 'OpenAI Responses -> OpenAI Chat',
    analysis: {attempts: [{providerId: 'p', status: 200, reason: 'served'}]},
  }), null);
});

test('API 日志协议缩写：oc / or / cl，同协议写 oc->oc', () => {
  assert.equal(lib.protocolShortCode('OpenAI Chat'), 'oc');
  assert.equal(lib.protocolShortCode('OpenAI Responses'), 'or');
  assert.equal(lib.protocolShortCode('Claude'), 'cl');
  assert.equal(lib.protocolShortCode('oc'), 'oc');
  // 完整流向：上游 -> 客户端，两侧各用自己的缩写。
  assert.equal(lib.compactProtocolFlow('OpenAI Chat -> Claude'), 'oc->cl');
  assert.equal(lib.compactProtocolFlow('OpenAI Chat -> OpenAI Responses'), 'oc->or');
  // 未知协议保留首字母大写，空值不伪装成某种协议。
  assert.equal(lib.protocolShortCode('Gemini'), 'G');
  assert.equal(lib.compactProtocolFlow('OpenAI Chat -> OpenAI Chat'), 'oc->oc');
  assert.equal(lib.compactProtocolFlow('OpenAI Chat'), 'oc->oc');
  assert.equal(lib.compactProtocolFlow(''), '—');
});

test('外部 DNS 公网地址不依赖 Cloudflare tunnel', () => {
  const access = {
    enabled: true,
    provider: 'external',
    mode: 'external_dns',
    exposeApi: true,
    exposeUi: true,
    customDomain: 'api.example.com',
    uiDomain: 'console.example.com',
    publicBaseUrl: 'https://api.example.com',
    uiPublicBaseUrl: 'https://console.example.com',
    expose: 'all',
    status: 'external_dns_active',
    statusMessage: '',
  };
  assert.equal(lib.activePublicBaseURL(access, false), 'https://api.example.com');
  assert.equal(lib.activeUIPublicBaseURL(access, false), 'https://console.example.com');
  assert.equal(lib.publicAccessMetricValue(true, 'external_dns'), '外部 DNS');
  assert.equal(lib.publicAccessStatusLabel('external_dns_active'), '外部 DNS 已启用');
  assert.equal(lib.publicAccessStatusLabel('external_dns_incomplete'), '外部 DNS 待补全');
  assert.equal(lib.activePublicBaseURL({...access, exposeApi: false}, false), '');
  assert.equal(lib.activeUIPublicBaseURL({...access, enabled: false}, false), '');
});

test('API Key 复制根地址跟随三种公网方式的唯一 API 域名', () => {
  const endpoints = [{protocol: 'openai_chat', basePath: '/v1', listenHost: '127.0.0.1', listenPort: 18093}];
  const cases = [
    {
      name: '临时隧道',
      running: true,
      access: {
        enabled: true, provider: 'cloudflare', mode: 'random_tunnel', exposeApi: true, exposeUi: true,
        expose: 'all', status: 'runtime_url_recorded', statusMessage: '',
        tunnel: {status: 'running', mode: 'quick', publicUrl: 'https://random.trycloudflare.com', uiPublicUrl: 'https://random.trycloudflare.com'},
      },
      want: 'https://random.trycloudflare.com',
    },
    {
      name: 'Cloudflare 自有域名',
      running: true,
      access: {
        enabled: true, provider: 'cloudflare', mode: 'custom_domain', exposeApi: true, exposeUi: true,
        customDomain: 'api.example.com', uiDomain: 'console.example.com', expose: 'all', status: 'configured_pending_tunnel', statusMessage: '',
        publicBaseUrl: 'https://api.example.com', uiPublicBaseUrl: 'https://console.example.com',
        tunnel: {status: 'running', mode: 'custom', publicUrl: 'https://api.example.com', uiPublicUrl: 'https://console.example.com'},
      },
      want: 'https://api.example.com',
    },
    {
      name: '外部 DNS',
      running: false,
      access: {
        enabled: true, provider: 'external', mode: 'external_dns', exposeApi: true, exposeUi: true,
        customDomain: 'api.example.com', uiDomain: 'console.example.com', expose: 'all', status: 'external_dns_active', statusMessage: '',
        publicBaseUrl: 'https://api.example.com', uiPublicBaseUrl: 'https://console.example.com',
      },
      want: 'https://api.example.com',
    },
  ];

  for (const item of cases) {
    assert.equal(lib.activePublicBaseURL(item.access, item.running), item.want, item.name);
    assert.equal(lib.apiKeyGatewayRoot(endpoints, lib.activePublicBaseURL(item.access, item.running)), item.want, item.name);
    assert.equal(
      lib.apiKeyClientBaseURL({outputProtocol: 'openai_chat'}, endpoints, lib.activePublicBaseURL(item.access, item.running)),
      `${item.want}/v1`,
      item.name,
    );
  }

  // 只开放管理页域名时，UI 域名绝不能作为 API Key 的复制根地址。
  const uiOnly = {
    enabled: true, provider: 'external', mode: 'external_dns', exposeApi: false, exposeUi: true,
    customDomain: '', uiDomain: 'console.example.com', expose: 'all', status: 'external_dns_active', statusMessage: '',
    publicBaseUrl: '', uiPublicBaseUrl: 'https://console.example.com',
  };
  assert.equal(lib.activePublicBaseURL(uiOnly, false), '');
  assert.equal(lib.apiKeyGatewayRoot(endpoints, lib.activePublicBaseURL(uiOnly, false)), 'http://127.0.0.1:18093');
});

test('Provider 预设 hostSuffix：CloudBase 环境子域也能匹配品牌', () => {
  const preset = {
    id: 'tencent-cloudbase',
    name: '腾讯云 CloudBase AI',
    section: 'vendor',
    authType: 'api_key',
    protocol: 'openai_chat',
    baseUrl: 'https://YOUR-ENV-ID.api.tcloudbasegateway.com/v1/ai/cloudbase',
    hostSuffix: 'api.tcloudbasegateway.com',
  };
  const provider = {
    id: '腾讯云',
    name: '腾讯云',
    protocol: 'openai_responses',
    baseUrl: 'https://dev-d5gze50axaadb179e.api.tcloudbasegateway.com/v1/ai/cloudbase',
    authType: 'api_key',
  };
  assert.equal(lib.presetMatchesProvider(preset, provider), true);
  assert.equal(lib.presetMatchesProvider(preset, {
    ...provider,
    baseUrl: 'https://api.tcloudbasegateway.com.evil.example/v1/ai/cloudbase',
  }), false);
});

test('CloudBase 官方额度入口只从自定义连接器的环境域名推导', () => {
  const provider = {
    id: '腾讯云',
    name: '腾讯云 CloudBase AI',
    protocol: 'openai_chat',
    baseUrl: 'http://127.0.0.1:19792/v1',
    authType: 'api_key',
    customProviderId: 'tencent-cloudbase-growth',
    providerScript: {
      upstreamBaseUrl: 'https://dev-d5gze50axaadb179e.api.tcloudbasegateway.com/v1/functions/aiProxy',
    },
  };
  assert.equal(
    lib.providerOfficialUsageURL(provider),
    'https://tcb.cloud.tencent.com/dev?envId=dev-d5gze50axaadb179e#/ai?tab=model-usage',
  );
  assert.equal(lib.providerOfficialUsageURL({...provider, customProviderId: 'other'}), '');
  assert.equal(lib.providerOfficialUsageURL({...provider, providerScript: {upstreamBaseUrl: 'https://example.com/aiProxy'}}), '');
});

test('单价格式化保留有效精度并去掉末尾多余 0', () => {
  assert.equal(lib.formatUSDPerMTok(0), '—');
  assert.equal(lib.formatUSDPerMTok(undefined), '—');
  assert.equal(lib.formatUSDPerMTok(0.003), '0.003');
  assert.equal(lib.formatUSDPerMTok(0.075), '0.075');
  assert.equal(lib.formatUSDPerMTok(1.5), '1.5');
  assert.equal(lib.formatUSDPerMTok(15), '15');
  assert.equal(lib.formatUSDPerMTok(0.0000005), '0.0000005');
});

test('成本单元格三态展示区分未计价与零元计价', () => {
  assert.equal(lib.formatCostCell(0, 0), '');
  assert.equal(lib.formatCostCell(undefined, undefined), '');
  assert.equal(lib.formatCostCell(0, 3), '$0.0000');
  assert.equal(lib.formatCostCell(350_000, 2), '$0.3500');
});

test('模型生效单价按 Provider 精确 -> Provider 默认 -> 全局精确 -> 全局默认 匹配', () => {
  const prices = [
    {providerId: '*', modelId: '*', inputUsdPerMTok: 1, outputUsdPerMTok: 2, cacheReadUsdPerMTok: 0.1, cacheWriteUsdPerMTok: 0.2},
    {providerId: '*', modelId: 'hy4-flash-free', inputUsdPerMTok: 0.075, outputUsdPerMTok: 0.3, cacheReadUsdPerMTok: 0.003, cacheWriteUsdPerMTok: 0.003},
    {providerId: 'p1', modelId: '*', inputUsdPerMTok: 5, outputUsdPerMTok: 10, cacheReadUsdPerMTok: 0.5, cacheWriteUsdPerMTok: 1},
    {providerId: 'p1', modelId: 'hy4-flash-free', inputUsdPerMTok: 0.01, outputUsdPerMTok: 0.02, cacheReadUsdPerMTok: 0, cacheWriteUsdPerMTok: 0},
  ];
  assert.equal(lib.resolveEffectiveModelPrice(prices, 'p1', 'hy4-flash-free').source, 'provider_exact');
  assert.equal(lib.resolveEffectiveModelPrice(prices, 'p1', 'other-model').source, 'provider_wildcard');
  assert.equal(lib.resolveEffectiveModelPrice(prices, 'p2', 'alias -> hy4-flash-free').source, 'global_exact');
  assert.equal(lib.resolveEffectiveModelPrice(prices, 'p2', 'unknown').source, 'global_wildcard');
  assert.equal(lib.resolveEffectiveModelPrice([], 'p2', 'unknown').source, 'none');
});

test('成本 BI 报表分组汇总、未计价沉底排序与仅看已计价过滤', () => {
  const providers = [
    {id: 'p1', name: '主力通道', protocol: 'openai_chat', baseUrl: '', apiKeySource: '', defaultModel: '', healthStatus: 'healthy'},
    {id: 'p2', name: '备用通道', protocol: 'claude', baseUrl: '', apiKeySource: '', defaultModel: '', healthStatus: 'healthy'},
  ];
  const rows = [
    {providerId: 'p2', model: 'unpriced-model', requestCount: 20, inputTokens: 10000, outputTokens: 2000, cacheTokens: 0, pricedCount: 0, costMicros: 0},
    {providerId: 'p1', model: 'm-cheap', requestCount: 10, inputTokens: 1000, outputTokens: 500, cacheTokens: 100, pricedCount: 10, costMicros: 5000},
    {providerId: 'p1', model: 'm-expensive', requestCount: 5, inputTokens: 2000, outputTokens: 1000, cacheTokens: 200, cacheWriteTokens: 50, pricedCount: 2, costMicros: 25000},
  ];
  const {groups, flatRows} = lib.buildCostReportGroups(rows, providers, {sortBy: 'cost'});
  assert.equal(groups.length, 2);
  assert.equal(groups[0].providerId, 'p1');
  assert.equal(groups[0].costMicros, 30000);
  assert.equal(groups[0].pricedCount, 12);
  assert.equal(groups[0].requestCount, 15);
  assert.equal(groups[0].models[0].model, 'm-expensive');
  assert.equal(groups[1].providerId, 'p2');
  assert.equal(flatRows[2].model, 'unpriced-model');

  const onlyPriced = lib.buildCostReportGroups(rows, providers, {onlyPriced: true});
  assert.equal(onlyPriced.groups.length, 1);
  assert.equal(onlyPriced.flatRows.length, 2);
});

test('网关互联供下游接入的本机公网与局域网地址推导', () => {
  const lanEndpoints = [{protocol: 'openai_chat', basePath: '/v1', listenHost: '192.168.10.20', listenPort: 18093}];
  const wildcardEndpoints = [{protocol: 'openai_chat', basePath: '/v1', listenHost: '0.0.0.0', listenPort: 18093}];
  const loopbackEndpoints = [{protocol: 'openai_chat', basePath: '/v1', listenHost: '127.0.0.1', listenPort: 18093}];

  assert.equal(lib.lanGatewayAccessURL(lanEndpoints, false), '');
  assert.equal(lib.lanGatewayAccessURL(lanEndpoints, true), 'http://192.168.10.20:18093');
  assert.equal(lib.lanGatewayAccessURL(wildcardEndpoints, true), '');
  assert.equal(lib.lanGatewayAccessURL(loopbackEndpoints, true), '');

  const splitUiOnly = {
    enabled: true, provider: 'external', mode: 'external_dns', exposeApi: false, exposeUi: true,
    customDomain: '', uiDomain: 'console.example.com', expose: 'all',
    status: 'external_dns_active', statusMessage: '',
    publicBaseUrl: '', uiPublicBaseUrl: 'https://console.example.com',
  };
  const uiOnlyResult = lib.peerIngressEndpoints(lanEndpoints, splitUiOnly, true);
  assert.equal(uiOnlyResult.publicUrl, '');
  assert.equal(uiOnlyResult.publicUiOnly, true);
  assert.equal(uiOnlyResult.lanUrl, 'http://192.168.10.20:18093');

  const splitBoth = {
    ...splitUiOnly,
    exposeApi: true,
    customDomain: 'api.example.com',
    publicBaseUrl: 'https://api.example.com/',
  };
  const bothResult = lib.peerIngressEndpoints(lanEndpoints, splitBoth, false);
  assert.equal(bothResult.publicUrl, 'https://api.example.com');
  assert.equal(bothResult.publicUiOnly, false);
  assert.equal(bothResult.lanUrl, '');
  assert.equal(bothResult.lanEnabled, false);
  assert.equal(bothResult.loopbackUrl, 'http://127.0.0.1:18093');
});

test('Codex 一键修改脚本同步清理 config.toml 与 agents/*.toml 的子 agent 独立模型', () => {
  const script = lib.buildApiKeyCodexConfigPatchScript(
    'model_provider = "key1"\nmodel = "default[1m]"\nmodel_providers.key1 = { name = "key1", base_url = "http://127.0.0.1:18093/openai/v1" }\n',
  );
  assert.ok(script.includes('strip_subagent_overrides'), '修改脚本应包含子 agent 覆写清理逻辑');
  assert.ok(script.includes('default_subagent_model'), '修改脚本应清理 default_subagent_model');
  assert.ok(script.includes('"agents"'), '修改脚本应扫描 ~/.codex/agents/*.toml');

  // 若本机存在 python3，直接在临时 HOME 下真跑一次脚本验证 TOML 清理结果与多行字符串安全性。
  let pyBin = '';
  for (const cand of ['/Users/luca/miniforge3/envs/py311/bin/python', 'python3']) {
    try {
      execFileSync(cand, ['--version'], {stdio: 'ignore'});
      pyBin = cand;
      break;
    } catch {}
  }
  if (pyBin) {
    const tmpHome = mkdtempSync(join(tmpdir(), 'gw-codex-patch-'));
    try {
      const codexDir = join(tmpHome, '.codex');
      const agentsDir = join(codexDir, 'agents');
      mkdirSync(agentsDir, {recursive: true});
      writeFileSync(join(codexDir, 'config.toml'), [
        'model_providers.key1 = { name = "key1", base_url = "http://127.0.0.1:18093/openai/v1" }',
        '',
        '[agents]',
        'max_concurrent_threads_per_session = 6',
        'default_subagent_model = "gpt-5.6-terra"',
        '',
        '[agents.log_scout]',
        'model = "gpt-5.2"',
        '',
        '[profiles.keep]',
        'model = "keep-profile"',
        '',
        '[memories]',
        'generate_memories = true',
        'use_memories = true',
        'extract_model = "p1[1m]"',
        '',
      ].join('\n'));
      writeFileSync(join(agentsDir, 'log-scout.toml'), [
        'name = "log_scout"',
        'model = "gpt-5.2"',
        'model_reasoning_effort = "low"',
        'developer_instructions = """',
        'model = "inside-multiline"',
        '"""',
        '',
      ].join('\n'));

      const match = script.match(/<<'PYEOF'\n([\s\S]*?)\nPYEOF/);
      if (match) {
        execFileSync(pyBin, ['-c', match[1]], {env: {...process.env, HOME: tmpHome}});
        const gotCfg = readFileSync(join(codexDir, 'config.toml'), 'utf8');
        const gotRole = readFileSync(join(agentsDir, 'log-scout.toml'), 'utf8');
        assert.ok(!gotCfg.includes('default_subagent_model'), gotCfg);
        assert.ok(!gotCfg.includes('gpt-5.2'), gotCfg);
        assert.ok(gotCfg.includes('model = "keep-profile"'), gotCfg);
        assert.ok(gotCfg.includes('generate_memories = true'), gotCfg);
        assert.ok(gotCfg.includes('use_memories = true'), gotCfg);
        assert.ok(gotCfg.includes('extract_model = "default[1m]"'), gotCfg);
        assert.ok(gotCfg.includes('consolidation_model = "default[1m]"'), gotCfg);
        assert.ok(!gotCfg.includes('p1[1m]'), gotCfg);
        assert.ok(!gotCfg.includes('model_providers.key1 = {'), gotCfg);
        assert.equal(gotCfg.split('[model_providers.key1]').length - 1, 1, gotCfg);
        assert.ok(!gotRole.includes('model = "gpt-5.2"'), gotRole);
        assert.ok(gotRole.includes('model = "inside-multiline"'), gotRole);

        // 验证首次运行在无 AGENTS.md 时自动创建受控区块，切到 provider_index 后原地升级，且还原脚本会清理它
        const gotAgents1 = readFileSync(join(codexDir, 'AGENTS.md'), 'utf8');
        assert.ok(gotAgents1.includes('lpg-codex-agents-version: 2; schedule-mode: order'), gotAgents1);
        assert.ok(gotAgents1.includes('v1 经典子 agent'), gotAgents1);

        const scriptIdx = lib.buildApiKeyCodexConfigPatchScript(
          'model_provider = "key1"\nmodel = "default[1m]"\nmodel_providers.key1 = { name = "key1", base_url = "http://127.0.0.1:18093/openai/v1" }\n',
          [],
          'provider_index',
        );
        const matchIdx = scriptIdx.match(/<<'PYEOF'\n([\s\S]*?)\nPYEOF/);
        assert.ok(matchIdx);
        // 额外塞入旧手工两行，验证升级时不重复保留
        writeFileSync(join(codexDir, 'AGENTS.md'), gotAgents1 + '\n模型继承注意（重要）：\n- 调用 `spawn_agent` 派发子 agent 时，禁止填写 `model` 参数（尤其不要填 "default"）。\n');
        execFileSync(pyBin, ['-c', matchIdx[1]], {env: {...process.env, HOME: tmpHome}});
        const gotAgents2 = readFileSync(join(codexDir, 'AGENTS.md'), 'utf8');
        assert.ok(gotAgents2.includes('schedule-mode: provider_index'), gotAgents2);
        assert.ok(gotAgents2.includes('`p1[4m]`～`p6[4m]`'), gotAgents2);
        assert.ok(gotAgents2.includes('v2 子 agent'), gotAgents2);
        assert.ok(gotAgents2.includes('同一个 `pN` 行'), gotAgents2);
        assert.ok(!gotAgents2.includes('模型继承注意（重要）：'), gotAgents2);
        assert.equal(gotAgents2.split('LPG-CODEX-AGENTS:BEGIN').length - 1, 1);

        const restoreScript = lib.buildApiKeyCodexRestoreOfficialScript();
        const matchRestore = restoreScript.match(/<<'PYEOF'\n([\s\S]*?)\nPYEOF/);
        assert.ok(matchRestore);
        execFileSync(pyBin, ['-c', matchRestore[1]], {env: {...process.env, HOME: tmpHome}});
        const gotAgentsRestored = readFileSync(join(codexDir, 'AGENTS.md'), 'utf8');
        assert.ok(!gotAgentsRestored.includes('LPG-CODEX-AGENTS:BEGIN'), gotAgentsRestored);
      }
    } finally {
      rmSync(tmpHome, {recursive: true, force: true});
    }
  }
});

test('页面额度自动刷新开关默认开启并支持关闭与恢复', () => {
  const prevWindow = globalThis.window;
  const store = new Map();
  let eventCount = 0;
  globalThis.window = {
    localStorage: {
      getItem: (k) => (store.has(k) ? store.get(k) : null),
      setItem: (k, v) => store.set(k, String(v)),
      removeItem: (k) => store.delete(k),
    },
    dispatchEvent: () => { eventCount += 1; return true; },
  };
  try {
    assert.equal(lib.readUIUsageAutoPollEnabled(), true);
    lib.writeUIUsageAutoPollEnabled(false);
    assert.equal(lib.readUIUsageAutoPollEnabled(), false);
    lib.writeUIUsageAutoPollEnabled(true);
    assert.equal(lib.readUIUsageAutoPollEnabled(), true);
    assert.equal(eventCount, 2);
  } finally {
    globalThis.window = prevWindow;
  }
});


test('diffFreshLogRows 与 mergeFreshLogAnimations 增量合并不打断已有行动画', () => {
  const rowKey = (item) => `${item.id}-${item.model}-${item.latencyMs}`;
  const existingRows = [
    {id: 10, model: 'm1', latencyMs: 100},
    {id: 9, model: 'm1', latencyMs: 90},
  ];
  const incomingSame = [
    {id: 10, model: 'm1', latencyMs: 100},
    {id: 9, model: 'm1', latencyMs: 90},
    {id: 8, model: 'm1', latencyMs: 1200},
  ];
  // 长耗时老请求插在后面时不应被当作新行插入表头
  assert.deepEqual(lib.diffFreshLogRows(existingRows, incomingSame, rowKey), []);

  const incomingNew = [
    {id: 12, model: 'm1', latencyMs: 50},
    {id: 11, model: 'm1', latencyMs: 60},
    ...existingRows,
  ];
  const added = lib.diffFreshLogRows(existingRows, incomingNew, rowKey);
  assert.deepEqual(added.map((x) => x.id), [12, 11]);

  const t0 = lib.mergeFreshLogAnimations({}, ['11-m1-60'], 1000, 2000);
  assert.equal(t0['11-m1-60'].delayMs, 0);
  assert.equal(t0['11-m1-60'].expiresAt, 3000);

  // 500ms 后又来一条 12：原有 11 保留 delayMs=0 与 expiresAt=3000 不被打断
  const t1 = lib.mergeFreshLogAnimations(t0, ['12-m1-50'], 1500, 2000);
  assert.equal(t1['11-m1-60'].delayMs, 0);
  assert.equal(t1['11-m1-60'].expiresAt, 3000);
  assert.equal(t1['12-m1-50'].delayMs, 0);
  assert.equal(t1['12-m1-50'].expiresAt, 3500);

  // 到 3100ms 时只清理 11，12 继续保留
  const t2 = lib.pruneExpiredFreshLogAnimations(t1, 3100);
  assert.equal(t2['11-m1-60'], undefined);
  assert.equal(t2['12-m1-50'].expiresAt, 3500);
});

test('computeStableLogsRowHeight 取中位数不被首行双行供应商带偏', () => {
  assert.equal(lib.computeStableLogsRowHeight([41, 31, 31, 31, 31]), 31);
  assert.equal(lib.computeStableLogsRowHeight([31, 41, 41, 41, 41]), 41);
  assert.equal(lib.computeStableLogsRowHeight([]), 0);
});

test('trafficLogServing：provider_index 固定行号显示 pN，不是备选 N', () => {
  const providers = [
    {id: 'tuya', name: '公司月度api'},
    {id: 'pod', name: 'pod'},
    {id: 'opencode-go', name: 'OpenCode Go'},
  ];
  const routes = [{id: 'r1', providerId: 'tuya'}];
  const apiKeys = [{
    id: 'k1', name: 'key1', key: 'sk', routeId: 'r1', enabled: true,
    scheduleMode: 'provider_index',
    fallbackProviderIds: ['pod', 'opencode-go'],
    fallbackModels: ['gemini-4-hydrogen', 'deepseek-v4.1-flash'],
  }];
  const p3 = {
    apiKeyId: 'k1', routeId: 'r1', providerId: 'opencode-go',
    model: 'p3[1m] -> deepseek-v4.1-flash',
    analysis: {scheduleMode: 'provider_index'},
  };
  const p3Serving = lib.trafficLogServing(p3, providers, routes, apiKeys);
  assert.equal(p3Serving.providerIndex, 3, 'p3 固定对应第 3 行');
  assert.equal(p3Serving.rank, 0, '序号绑定不产生备选位次');

  const p2Serving = lib.trafficLogServing({...p3, providerId: 'pod', model: 'p2[1m] -> gemini-4-hydrogen'}, providers, routes, apiKeys);
  assert.equal(p2Serving.providerIndex, 2);
  const p1Serving = lib.trafficLogServing({...p3, providerId: 'tuya', model: 'p1[1m] -> deepseek-v4.1-flash'}, providers, routes, apiKeys);
  assert.equal(p1Serving.providerIndex, 1, 'p1 也是固定行号，不显示成备选');

  // 兼容旧日志没有 analysis.scheduleMode 时回退到 Key 当前模式。
  const legacy = lib.trafficLogServing({...p3, analysis: undefined}, providers, routes, apiKeys);
  assert.equal(legacy.providerIndex, 3);

  // 其它调度模式保持「首选未服务 → 备选 N」语义。
  const orderKey = [{...apiKeys[0], scheduleMode: 'order'}];
  const orderLog = {...p3, analysis: {scheduleMode: 'order'}};
  const orderServing = lib.trafficLogServing(orderLog, providers, routes, orderKey);
  assert.equal(orderServing.rank, 2, 'order 模式下 opencode-go 是备选链第 2 位');
});

test('trafficLogServing：provider_index 下具体模型名按键链路反查固定行号', () => {
  const providers = [{id: 'a', name: 'a'}, {id: 'b', name: 'b'}];
  const routes = [{id: 'r', providerId: 'a'}];
  const key = {
    id: 'k', name: 'k', key: 'sk', routeId: 'r', enabled: true,
    scheduleMode: 'provider_index', fallbackProviderIds: ['b'],
    fallbackModels: ['model-b'],
  };
  const log = {apiKeyId: 'k', routeId: 'r', providerId: 'b', model: 'model-b'};
  const serving = lib.trafficLogServing(log, providers, routes, [key]);
  assert.equal(serving.providerIndex, 2, '命中第 2 行锁定模型');
});

// ── Gemini 路由测试回放解析 ───────────────────────────────────────────────
test('Gemini 路由测试响应能解析正文、thought 与 usage', () => {
  const body = {
    candidates: [{
      content: {
        parts: [
          {text: 'pong '},
          {text: '先想一下', thought: true},
          {text: 'gemini'},
        ],
      },
      finishReason: 'STOP',
    }],
    usageMetadata: {
      promptTokenCount: 11,
      candidatesTokenCount: 3,
      cachedContentTokenCount: 4,
      thoughtsTokenCount: 2,
      totalTokenCount: 14,
    },
    modelVersion: 'gemini-smoke',
  };
  const result = lib.chatTestAnswer({
    success: true,
    model: '',
    responseBody: JSON.stringify(body),
    preview: '',
    error: '',
  });
  assert.equal(result.text, 'pong gemini');
  assert.equal(result.reasoning, '先想一下');
  assert.equal(result.parsed, true);
  assert.equal(result.model, 'gemini-smoke');
  assert.ok(result.usage.includes('输入 11'), result.usage);
  assert.ok(result.usage.includes('输出 3'), result.usage);
  assert.ok(result.usage.includes('缓存读 4'), result.usage);
  assert.ok(result.usage.includes('思考 2'), result.usage);
});

test('Gemini 路由测试 SSE 能解析正文、thought 与 usageMetadata', () => {
  const raw = [
    'data: {"candidates":[{"content":{"parts":[{"text":"pong "}]}}],"usageMetadata":{"promptTokenCount":11}}',
    '',
    'data: {"candidates":[{"content":{"parts":[{"text":"想想","thought":true},{"text":"gemini"}]},"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":3,"totalTokenCount":14}}',
    '',
  ].join('\n');
  const result = lib.chatTestAnswer({
    success: true,
    model: '',
    responseBody: raw,
    preview: '',
    error: '',
  });
  assert.equal(result.text, 'pong gemini');
  assert.equal(result.reasoning, '想想');
  assert.equal(result.parsed, true);
  assert.ok(result.usage.includes('输入 11'), result.usage);
  assert.ok(result.usage.includes('输出 3'), result.usage);
});

// ── Provider 自动协议推导与多协议能力 ───────────────────────────────────────
test('inferUpstreamProtocol：按标准 URL 形状自动推导兜底协议', () => {
  const commandCode = {
    protocol: 'openai_chat',
    protocolSupport: ['openai_chat', 'openai_responses', 'claude'],
    protocolEndpoints: {
      openai_chat: 'https://api.commandcode.ai/provider/v1/chat/completions',
      openai_responses: 'https://api.commandcode.ai/provider/v1/responses',
      claude: 'https://api.commandcode.ai/provider/v1/messages',
    },
  };
  assert.equal(lib.inferUpstreamProtocol('https://api.commandcode.ai/provider/v1', commandCode.protocolEndpoints, 'openai_chat'), 'openai_chat');
  assert.equal(lib.inferUpstreamProtocol('https://generativelanguage.googleapis.com/v1beta'), 'gemini');
  assert.equal(lib.inferUpstreamProtocol('https://api.anthropic.com'), 'claude');
  assert.equal(lib.inferUpstreamProtocol('https://relay.example/anthropic'), 'claude');
  assert.equal(lib.inferUpstreamProtocol('https://relay.example/v1/responses'), 'openai_responses');
  assert.equal(lib.inferUpstreamProtocol('https://relay.example/v1beta/models'), 'gemini');
  assert.equal(lib.inferUpstreamProtocol('https://generativelanguage.googleapis.com/v1beta/openai'), 'openai_chat');
  assert.equal(lib.inferUpstreamProtocol('https://relay.example/root', {gemini: 'https://relay.example/root'}), 'gemini');
});

test('providerSupportProtocols：合并兜底、探测与显式端点且含 Gemini', () => {
  const protocols = lib.providerSupportProtocols({
    protocol: 'openai_chat',
    protocolSupport: ['openai_responses', 'claude'],
    protocolEndpoints: {
      openai_chat: 'https://api.commandcode.ai/provider/v1',
      claude: 'https://api.commandcode.ai/provider/v1/messages',
      gemini: 'https://relay.example/v1beta',
    },
  });
  assert.deepEqual(protocols, ['openai_chat', 'openai_responses', 'claude', 'gemini']);
});

test('providerSupportProtocols 与 protocolTone：协议显示顺序固定且每种协议颜色唯一稳定', () => {
  const protocols = lib.providerSupportProtocols({
    protocol: 'openai_responses',
    protocolSupport: ['gemini', 'claude', 'openai_chat', 'custom_unknown'],
    protocolEndpoints: {
      claude: 'https://relay.example/v1/messages',
      openai_chat: 'https://relay.example/v1/chat/completions',
      ignored_proto: 'https://relay.example/ignored',
    },
  });
  assert.deepEqual(protocols, ['openai_chat', 'openai_responses', 'claude', 'gemini']);

  assert.equal(lib.protocolTone('openai_chat'), 'blue');
  assert.equal(lib.protocolTone('openai_responses'), 'amber');
  assert.equal(lib.protocolTone('claude'), 'purple');
  assert.equal(lib.protocolTone('gemini'), 'green');
  assert.equal(lib.flowBadgeTone('Gemini'), 'green');
});

test('providerAuthHeaderForProtocols：单协议走原生头，多协议走 Authorization', () => {
  assert.equal(lib.providerAuthHeaderForProtocols(['gemini']), 'x-goog-api-key');
  assert.equal(lib.providerAuthHeaderForProtocols(['claude']), 'x-api-key');
  assert.equal(lib.providerAuthHeaderForProtocols(['openai_chat', 'openai_responses', 'claude']), 'Authorization');
});

test('providerAuthTypeParam：编辑 peer 记录时保留 peer，未知值仍回落 api_key', () => {
  assert.equal(lib.providerAuthTypeParam('peer'), 'peer');
  assert.equal(lib.providerAuthTypeParam('api_key'), 'api_key');
  assert.equal(lib.providerAuthTypeParam('not-a-real-auth-type'), 'api_key');
});

test('providerPresetProtocolEndpoints：Command Code 预设自动带出三条官方端点且不伪造 Gemini', () => {
  const endpoints = lib.providerPresetProtocolEndpoints({
    protocol: 'openai_chat',
    protocolEndpoints: {
      openai_chat: 'https://api.commandcode.ai/provider/v1/chat/completions',
      openai_responses: 'https://api.commandcode.ai/provider/v1/responses',
      claude: 'https://api.commandcode.ai/provider/v1/messages',
    },
  });
  assert.deepEqual(endpoints, {
    openai_chat: 'https://api.commandcode.ai/provider/v1/chat/completions',
    openai_responses: 'https://api.commandcode.ai/provider/v1/responses',
    claude: 'https://api.commandcode.ai/provider/v1/messages',
    gemini: '',
  });
});

test('isCommandCodeBaseURL 只匹配官方 api.commandcode.ai 的 /provider 根系', () => {
  assert.equal(lib.isCommandCodeBaseURL('https://api.commandcode.ai/provider'), true);
  assert.equal(lib.isCommandCodeBaseURL('https://api.commandcode.ai/provider/v1'), true);
  assert.equal(lib.isCommandCodeBaseURL('https://api.commandcode.ai/provider/v1/chat/completions'), true);
  assert.equal(lib.isCommandCodeBaseURL('https://api.commandcode.ai/providers'), false);
  assert.equal(lib.isCommandCodeBaseURL('https://api.commandcode.ai/provider-v2'), false);
  assert.equal(lib.isCommandCodeBaseURL('https://relay.example.com/provider/v1'), false);
  assert.equal(lib.isCommandCodeBaseURL('not a url'), false);
});

test('自定义连接器额度：金额推导百分比并按币种格式化', () => {
  const rows = scriptQuota.buildScriptQuotaRows({
    available: true,
    title: '公司月度 API 额度',
    currency: 'USD',
    total: 100,
    used: 89.849036,
    remaining: 10.150964,
  });
  assert.equal(rows.length, 1);
  assert.equal(rows[0].label, '账户额度');
  assert.ok(Math.abs(rows[0].usedPercent - 89.849036) < 1e-9);
  assert.ok(Math.abs(scriptQuota.scriptQuotaUsedPercent(rows[0]) - 89.849036) < 1e-9);
  assert.equal(scriptQuota.formatScriptQuotaAmount(10.150964, 'USD'), '$10.15');
  assert.equal(scriptQuota.formatScriptQuotaAmount(0, 'USD'), '$0.00');
  assert.match(scriptQuota.scriptQuotaAmountNote(rows[0]), /剩余 \$10\.15/);
  assert.match(scriptQuota.scriptQuotaAmountNote(rows[0]), /总额 \$100\.00/);
});

test('自定义连接器额度：多窗口保留独立币种、重置时间和零余额', () => {
  const rows = scriptQuota.buildScriptQuotaRows({
    available: true,
    currency: 'USD',
    windows: [
      {id: 'monthly', label: '月度额度', total: 100, remaining: 0, resetsAt: '2027-01-01T00:00:00Z'},
      {id: 'trial', label: '试用额度', currency: 'CNY', total: 50, usedPercent: 20},
    ],
  });
  assert.equal(rows.length, 2);
  assert.equal(rows[0].remaining, 0);
  assert.equal(rows[0].used, 100);
  assert.equal(rows[0].usedPercent, 100);
  assert.equal(rows[1].currency, 'CNY');
  assert.equal(scriptQuota.scriptQuotaUsedPercent(rows[1]), 20);
  assert.equal(scriptQuota.formatScriptQuotaAmount(10, 'CNY'), '¥10.00');
});

test('自定义连接器额度：不可用或没有任何数值时不生成展示行', () => {
  assert.deepEqual(scriptQuota.buildScriptQuotaRows({available: false, total: 100}), []);
  assert.deepEqual(scriptQuota.buildScriptQuotaRows({available: true, title: '空额度'}), []);
  assert.deepEqual(scriptQuota.buildScriptQuotaRows(null), []);
});


test('resolveNextLogsPageSize 阻断同容器尺寸下混合行高引起的页容量来回震荡', () => {
  const layoutA = lib.buildLogsPageSizeLayoutKey({
    panelWidth: 1280,
    panelHeight: 720,
    advancedOpen: false,
    decisionOpen: false,
    columnsKey: 'time,model,provider,status',
  });
  let history = { layoutKey: '', seen: [10] };

  // 10 -> 18（首次量高，接受）
  let step = lib.resolveNextLogsPageSize({ current: 10, candidate: 18, layoutKey: layoutA, history });
  assert.equal(step.next, 18);
  history = step.history;

  // 18 行里出现双行 Provider / 滚动条变化，重新量出 13（未试过，接受）
  step = lib.resolveNextLogsPageSize({ current: 18, candidate: 13, layoutKey: layoutA, history });
  assert.equal(step.next, 13);
  history = step.history;

  // 13 行没有滚动条后可用高度恢复，又量出 18（同布局里已离开过 18，必须拒绝以免死循环抖动）
  step = lib.resolveNextLogsPageSize({ current: 13, candidate: 18, layoutKey: layoutA, history });
  assert.equal(step.next, 13);
  history = step.history;

  // 窗口真正放大或展开高级栏后，布局签名变化，允许重新适配到新页容量
  const layoutB = lib.buildLogsPageSizeLayoutKey({
    panelWidth: 1440,
    panelHeight: 900,
    advancedOpen: false,
    decisionOpen: false,
    columnsKey: 'time,model,provider,status',
  });
  step = lib.resolveNextLogsPageSize({ current: 13, candidate: 22, layoutKey: layoutB, history });
  assert.equal(step.next, 22);
});

test('readLogsRefreshMode / writeLogsRefreshMode 默认实时低延迟并按作用域持久化切换', () => {
  const store = new Map();
  const prevWindow = globalThis.window;
  globalThis.window = {
    localStorage: {
      getItem: (k) => (store.has(k) ? store.get(k) : null),
      setItem: (k, v) => { store.set(k, String(v)); },
      removeItem: (k) => { store.delete(k); },
    },
  };
  try {
    assert.equal(lib.readLogsRefreshMode('u1'), 'realtime');
    lib.writeLogsRefreshMode('disk_saver', 'u1');
    assert.equal(lib.readLogsRefreshMode('u1'), 'disk_saver');
    assert.equal(lib.readLogsRefreshMode('u2'), 'realtime');
    lib.writeLogsRefreshMode('realtime', 'u1');
    assert.equal(lib.readLogsRefreshMode('u1'), 'realtime');
  } finally {
    globalThis.window = prevWindow;
  }
});


// ── macOS 桌面 Mini 悬浮条纯函数 ──────────────────────────────────────────
test('formatWidgetTokens 与 formatWidgetSpeed：紧凑格式与精算/估算标记正确', () => {
  assert.equal(lib.formatWidgetTokens(980), '980 tok');
  assert.equal(lib.formatWidgetTokens(14250), '14.3k tok');
  assert.equal(lib.formatWidgetTokens(1250000), '1.25M tok');
  assert.equal(lib.formatWidgetSpeed(148.4, true), '148 tok/s');
  assert.equal(lib.formatWidgetSpeed(42.67, false), '~42.7 tok/s');
  assert.equal(lib.formatWidgetSpeed(0, false), '—');
});

test('buildWidgetMetricItems：默认按顺序输出速度与输出 Token，并支持别名去重后的模型名', () => {
  const call = {
    seq: 7,
    time: '2026-12-21T03:00:00Z',
    providerId: 'pod',
    providerName: 'Pod 上游',
    model: 'p2[1m] -> gemini-4-hydrogen',
    status: 200,
    inputTokens: 12000,
    outputTokens: 1280,
    cacheTokens: 8000,
    latencyMs: 3000,
    ttftMs: 500,
    outputTokPerSec: 512,
    speedExact: true,
    costMicros: 8400,
    priced: true,
  };
  const defaults = lib.buildWidgetMetricItems([], call, 0);
  assert.deepEqual(
    defaults.map((item) => [item.key, item.value]),
    [
      ['speed', '512 tok/s'],
      ['outputTokens', '1,280 tok'],
    ],
  );
  const custom = lib.buildWidgetMetricItems(['model', 'provider', 'ttft', 'inFlight', 'cost'], call, 2);
  assert.deepEqual(
    custom.map((item) => [item.key, item.value]),
    [
      ['model', 'gemini-4-hydrogen'],
      ['provider', 'Pod 上游'],
      ['ttft', '500ms'],
      ['inFlight', '2 路'],
      ['cost', '$0.0084'],
    ],
  );
});

test('normalizePromptTokenStats 与桌面悬浮条缓存命中率/请求模型：兼容缓存读写及映射口径', () => {
  // 1) 包含缓存读写的总输入口径（如 Claude 经网关归一化 / OpenCode Go）
  const inclusive = lib.normalizePromptTokenStats(1000, 600, 200);
  assert.equal(inclusive.totalInput, 1000);
  assert.equal(inclusive.nonCachedInput, 200);
  assert.equal(inclusive.hitRatePct, 60);

  // 2) 独占未缓存口径（input < cacheRead + cacheWrite）
  const exclusive = lib.normalizePromptTokenStats(10, 100, 50);
  assert.equal(exclusive.totalInput, 160);
  assert.equal(exclusive.nonCachedInput, 10);
  assert.equal(exclusive.hitRatePct, 62.5);

  // 3) 仅缓存写入、读取为 0 的独占口径
  const writeOnly = lib.normalizePromptTokenStats(50, 0, 1000);
  assert.equal(writeOnly.totalInput, 1050);
  assert.equal(writeOnly.nonCachedInput, 50);
  assert.equal(writeOnly.hitRatePct, 0);

  // 4) buildWidgetMetricItems 检验 cacheHitRate 与 requestedModel
  const readAndWriteItems = lib.buildWidgetMetricItems(
    ['requestedModel', 'model', 'cacheHitRate'],
    {
      seq: 10,
      time: '2026-12-22T02:00:00Z',
      providerId: 'pod',
      providerName: 'Pod',
      model: 'p5[1m] -> gemini-4-hydrogen',
      status: 200,
      inputTokens: 1000,
      outputTokens: 200,
      cacheTokens: 600,
      cacheWriteTokens: 200,
      latencyMs: 2000,
      ttftMs: 400,
      outputTokPerSec: 125,
      speedExact: true,
    },
    0,
  );
  assert.deepEqual(
    readAndWriteItems.map((item) => [item.key, item.value]),
    [
      ['requestedModel', 'p5[1m]'],
      ['model', 'gemini-4-hydrogen'],
      ['cacheHitRate', '60.0%'],
    ],
  );
  assert.ok(readAndWriteItems[2].title?.includes('缓存读 600') && readAndWriteItems[2].title?.includes('缓存写 200'));

  const writeOnlyItems = lib.buildWidgetMetricItems(
    ['requestedModel', 'cacheHitRate', 'inputTokens'],
    {
      seq: 11,
      time: '2026-12-22T02:01:00Z',
      providerId: 'claude',
      model: 'claude-sonnet-4-6',
      status: 200,
      inputTokens: 50,
      outputTokens: 100,
      cacheTokens: 0,
      cacheWriteTokens: 1000,
      latencyMs: 1500,
      ttftMs: 500,
      outputTokPerSec: 100,
      speedExact: true,
    },
    0,
  );
  assert.deepEqual(
    writeOnlyItems.map((item) => [item.key, item.value]),
    [
      ['requestedModel', 'claude-sonnet-4-6'],
      ['cacheHitRate', '0% · 写'],
      ['inputTokens', '1,050 tok'],
    ],
  );
});

test('buildWidgetMenuBarTitle：空闲、在飞、断连与错误状态正确', () => {
  const call = {
    seq: 12,
    time: '2026-12-22T02:10:00Z',
    providerId: 'pod',
    providerName: 'Pod',
    model: 'p1[1m] -> gemini-4-hydrogen',
    status: 200,
    inputTokens: 1000,
    outputTokens: 200,
    cacheTokens: 500,
    cacheWriteTokens: 0,
    latencyMs: 2000,
    ttftMs: 400,
    outputTokPerSec: 125,
    speedExact: true,
  };
  const idle = lib.buildWidgetMenuBarTitle(['speed', 'outputTokens'], undefined, 0, true);
  assert.equal(idle.text, 'LLM Gateway');
  assert.equal(idle.tone, 'muted');
  assert.ok(idle.tooltip.includes('等待模型调用'));

  const running = lib.buildWidgetMenuBarTitle(['speed'], undefined, 3, true);
  assert.equal(running.text, '推理中 · 3 路');
  assert.equal(running.tone, 'live');
  assert.ok(running.tooltip.includes('3 路并发'));

  const offline = lib.buildWidgetMenuBarTitle(['speed'], call, 0, false);
  assert.equal(offline.text, 'LLM Gateway');
  assert.equal(offline.tone, 'offline');
  assert.ok(offline.tooltip.includes('重连中'));

  const failed = lib.buildWidgetMenuBarTitle(['speed'], {...call, status: 500}, 0, true);
  assert.equal(failed.tone, 'bad');
  const canceled = lib.buildWidgetMenuBarTitle(['speed'], {...call, status: 499}, 0, true);
  assert.equal(canceled.tone, 'muted');
});

test('buildWidgetMenuBarTitle：按配置顺序最多展示 4 项并保留完整 tooltip', () => {
  const call = {
    seq: 9,
    time: '2026-12-22T02:20:00Z',
    providerId: 'p5',
    providerName: '公司月度api -ML',
    model: 'p1[1m] -> deepseek-v4.1-flash',
    status: 200,
    inputTokens: 1000,
    outputTokens: 18740,
    cacheTokens: 500,
    cacheWriteTokens: 200,
    latencyMs: 9393,
    ttftMs: 500,
    outputTokPerSec: 199.5,
    speedExact: false,
    costMicros: 8000,
    priced: true,
  };
  const result = lib.buildWidgetMenuBarTitle(
    ['requestedModel', 'outputTokens', 'speed', 'cacheHitRate', 'ttft', 'latency'],
    call,
    2,
    true,
  );
  assert.equal(result.text, 'p1[1m] · 输出 18.7k · ~200 tok/s · 缓存 50.0%');
  assert.equal(result.tone, 'live');
  assert.ok(result.tooltip.includes('LLM Protocol Gateway · HTTP 200'));
  assert.ok(result.tooltip.includes('请求模型：p1[1m]'));
  assert.ok(result.tooltip.includes('实际模型：deepseek-v4.1-flash'));
  assert.ok(result.tooltip.includes('Provider：公司月度api -ML'));
  assert.ok(result.tooltip.includes('输出 18,740 tok · 输入 1,000 tok（缓存读 500 · 缓存写 200）'));
  assert.ok(result.tooltip.includes('速度 ~200 tok/s · 首字 500ms · 耗时 9.39s'));
  assert.ok(result.tooltip.includes('并发 2 路'));
  assert.ok(!result.text.includes('500ms'));
});

test('buildWidgetMenuBarTitle：默认指标、只写缓存、无映射模型与超长模型截断', () => {
  const call = {
    seq: 10,
    time: '2026-12-22T02:30:00Z',
    providerId: 'claude',
    providerName: 'Claude',
    model: 'claude-sonnet-4-6',
    status: 200,
    inputTokens: 50,
    outputTokens: 120,
    cacheTokens: 0,
    cacheWriteTokens: 1000,
    latencyMs: 1500,
    ttftMs: 500,
    outputTokPerSec: 120,
    speedExact: true,
  };
  const defaults = lib.buildWidgetMenuBarTitle([], call, 0, true);
  assert.equal(defaults.text, '120 tok/s · 输出 120');
  assert.equal(defaults.tone, 'ok');

  const cacheWrite = lib.buildWidgetMenuBarTitle(['requestedModel', 'cacheHitRate'], call, 0, true);
  assert.equal(cacheWrite.text, 'claude-sonnet-4-6 · 缓存 0%·写');

  const longModel = 'provider-model-with-a-very-long-name-that-must-be-shortened';
  const truncated = lib.buildWidgetMenuBarTitle(['requestedModel'], {...call, model: longModel}, 0, true);
  assert.equal(truncated.text, `${longModel.slice(0, 23)}…`);
  assert.ok(truncated.tooltip.includes(longModel));
});

test('protocolEndpointDraft：自定义连接器/脚本 Provider 不携带旧本地端点，普通 Provider 保留独立端点', () => {
  const empty = {openai_chat: '', openai_responses: '', claude: '', gemini: ''};
  assert.deepEqual(
    lib.protocolEndpointDraft({
      baseUrl: 'http://127.0.0.1:19024/v1',
      customProviderId: 'company-monthly-api',
      providerScript: {upstreamBaseUrl: 'https://upstream.example/v1'},
      protocolEndpoints: {openai_responses: 'http://127.0.0.1:19811/v1', claude: 'http://127.0.0.1:19811/v1'},
    }),
    empty,
  );
  assert.deepEqual(
    lib.protocolEndpointDraft({
      baseUrl: 'http://127.0.0.1:19024/v1',
      providerScript: {upstreamBaseUrl: 'https://upstream.example/v1'},
      protocolEndpoints: {openai_responses: 'http://127.0.0.1:19811/v1'},
    }),
    empty,
  );
  assert.deepEqual(
    lib.protocolEndpointDraft({
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      protocolEndpoints: {
        openai_responses: 'https://api.commandcode.ai/provider/v1/responses',
        claude: 'https://api.commandcode.ai/provider/v1/messages',
      },
    }),
    {
      openai_chat: '',
      openai_responses: 'https://api.commandcode.ai/provider/v1/responses',
      claude: 'https://api.commandcode.ai/provider/v1/messages',
      gemini: '',
    },
  );
});
