// 46 only. Real built frontend + explicit in-memory API contracts on loopback.
// No business server, OPC source, serial device or live credentials are used.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const http = require('node:http');
const path = require('node:path');
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');
const dist = process.env.RCD_BROWSER_DIST || path.resolve(__dirname, '../../manager/web/dist');
const output = process.env.RCD_BROWSER_OUTPUT;
assert.ok(output && path.isAbsolute(output) && !fs.existsSync(output));
assert.ok(fs.existsSync(path.join(dist, 'index.html')));
const now = '2026-10-28T06:00:00Z', hash = 'a'.repeat(64), checks = [], errors = [], fixtureErrors = [], requests = [], inventories = [], clicked = [];
let currentStep = '';
const target = { source_id: 'fixture-a', port_id: '/fixture/P0', device_id: '11' };
const initialContent = Array.from({ length: 101 }, (_, i) => `[[rules]]\nkks_calc = "OUT_${i + 1}"\ndata_type = "uint"\nexpression = "INPUT + 1"\n`).join('\n');
const state = {
  groups: [{ id: 'line', name: '隔离采集组', default_source_id: 'fixture-a', revision: 3, source_count: 2, pending_command_count: 0, total_points: 51, good_points: 51, bad_points: 0 }],
  sources: ['fixture-a', 'fixture-b'].map((id, i) => ({ id, name: `隔离来源 ${i ? 'B' : 'A'}`, group_id: 'line', available_group_ids: ['line'], endpoint: `opc.tcp://${id}.invalid:4841`, enabled: true, revision: 7, security_policy: 'None', security_mode: 'None', has_password: false, catalog_state: 'Ready', connection_state: 'Connected', session_state: 'Active', subscription_state: 'Active', monitored_count: 51, good_points: 51, bad_points: 0, total_points: 51 })),
  sessions: [{ id: 'session-fixture', client_name: '隔离上级', remote_address: '127.0.0.1', selected_sources: { line: { source_id: 'fixture-a', revision: 1 } }, last_seen_at: now }],
  draft: { revision: 1, content: initialContent, valid: true, hash, problems: [] }, active: 3,
  inputs: [{ name: '9TEST_COM1', mode: 'fixed', targets: [target] }],
  modes: { 'fixture-a': 'local', 'fixture-b': 'local' }, configRevisions: { 'fixture-a': 'file-1', 'fixture-b': 'file-1' },
  validationValid: true, failNext: null,
  policy: { group_id: 'line', revision: 1, enabled: false, default_automatic: false, priority: ['fixture-a', 'fixture-b'], failure_seconds: 5, healthy_seconds: 5, cooldown_seconds: 10, compare_enabled: false, left_source_id: 'fixture-a', right_source_id: 'fixture-b', difference_seconds: 5, absolute_tolerance: 0, relative_tolerance: 0, max_skew_ms: 1000 }, automatic: false,
};
const version = (id = state.active, active = true) => ({ id, revision: id, hash, rule_count: 101, state: active ? 'active' : 'superseded', actor: 'isolated-fixture', created_at: now, activated_at: now, added_count: 1, changed_count: 0, removed_count: 0 });
const viewInput = value => ({ ...value, value: 1, state_text: '通信正常', status_code: 0, observed_at: now, resolved_target: value.targets[0] });
const command = i => ({ id: `cmd-${i}`, source_id: 'fixture-a', group_id: 'line', port: '/fixture/P0', kind: 'Write', node_id: 'P0_Send', state: i === 1 ? 'TimedOut' : 'Received', status_code: i === 1 ? 0x800a0000 : 0, request: '1108', response: i === 1 ? '' : '1', session_id: 'session-fixture', started_at: now, tracking: { protocol: 'tracked', phase: 'AckReceived', attempt_count: 2, sent_count: 2, audit_incomplete: false, history_gap: false } });
const detail = id => ({ command: command(Number(id.split('-')[1]) || 1), trace: { protocol: 'tracked', gateway_instance_id: 'gateway-fixture', boot_id: 'boot-fixture', history_gap: false, snapshot: { phase: 'AckReceived', ack_id: '18446744073709551610', accepted: true, attempt_count: 2, sent_count: 2, audit_incomplete: false, error: '', updated_at: now, attempts: [{ attempt: 1, sent: true, result: 'ack_timeout', at: now }, { attempt: 2, sent: true, result: 'AckReceived', at: now }] } } });
const staticServer = http.createServer((req, res) => {
  const p = new URL(req.url, 'http://127.0.0.1').pathname;
  if (!['GET', 'HEAD'].includes(req.method) || p.startsWith('/api/')) { fixtureErrors.push(`Escaped route ${req.method} ${p}`); res.writeHead(405).end(); return; }
  const file = path.resolve(dist, '.' + p);
  if (file !== dist && !file.startsWith(dist + path.sep)) { res.writeHead(403).end(); return; }
  const actual = fs.existsSync(file) && fs.statSync(file).isFile() ? file : path.join(dist, 'index.html');
  res.writeHead(200, { 'Content-Type': { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.jpg': 'image/jpeg' }[path.extname(actual)] || 'application/octet-stream', 'Cache-Control': 'no-store' });
  fs.createReadStream(actual).pipe(res);
});
(async () => {
  fs.mkdirSync(output, { mode: 0o700 });
  await new Promise(r => staticServer.listen(0, '127.0.0.1', r));
  const base = `http://127.0.0.1:${staticServer.address().port}`;
  const browser = await chromium.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: 1366, height: 900 }, locale: 'zh-CN', acceptDownloads: true, serviceWorkers: 'block' });
  await context.grantPermissions(['clipboard-read', 'clipboard-write']);
  await context.exposeBinding('recordFixtureButtonClick', (_source, item) => clicked.push({ step: currentStep, ...item }));
  const page = await context.newPage(); page.setDefaultTimeout(12000);
  page.on('pageerror', e => errors.push(e.message));
  page.on('framenavigated', frame => { if (frame === page.mainFrame()) console.log('NAV', frame.url()); });
  page.on('console', message => { if (message.text().startsWith('BUTTON_DEBUG')) console.log(message.text()); });
  await page.addInitScript(() => {
    const original = history.pushState.bind(history);
    history.pushState = (...args) => { console.log('BUTTON_DEBUG push', args[2]); return original(...args); };
    document.addEventListener('submit', event => console.log('BUTTON_DEBUG submit', event.target.outerHTML.slice(0, 100)), true);
    document.addEventListener('click', event => { const e = event.target.closest('button,a,summary'); if (e) void window.recordFixtureButtonClick({ tag: e.tagName, label: e.getAttribute('aria-label') || e.innerText, disabled: Boolean(e.disabled) }); }, true);
  });
  const list = (items, url) => { const limit = Number(url.searchParams.get('limit') || 50), offset = Number(url.searchParams.get('offset') || 0); return { items: items.slice(offset, offset + limit), total: items.length, limit, offset, revision: state.draft.revision }; };
  const apiCount = (method, p) => requests.filter(r => r.method === method && r.path === p).length;
  await context.route('**/*', async route => {
    const req = route.request(), url = new URL(req.url()), p = url.pathname, method = req.method();
    if (url.origin !== base) { fixtureErrors.push(`External request blocked ${url.href}`); return route.abort(); }
    if (!p.startsWith('/api/') && p !== '/healthz') return route.continue();
    const entry = { method, path: p, query: url.search, if_match: req.headers()['if-match'], body: method === 'GET' ? undefined : req.postDataJSON() }; requests.push(entry);
    const json = (v, status = 200) => { entry.response = { total: v?.total, limit: v?.limit, offset: v?.offset, revision: v?.revision }; return route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(v) }); };
    try {
      if (state.failNext && state.failNext.path === p && method !== 'GET') { const f = state.failNext; state.failNext = null; return json({ error: { code: f.status === 409 ? 'revision_conflict' : 'invalid_configuration', message: f.message } }, f.status); }
      if (p.endsWith('/export')) return route.fulfill({ headers: { 'Content-Disposition': 'attachment; filename="fixture.csv"' }, contentType: 'text/csv', body: 'node,value\nFIXTURE,1\n' });
      if (method === 'POST' && p === '/api/v1/groups') { const g = { ...entry.body, revision: 1, source_count: 0, pending_command_count: 0 }; state.groups.push(g); return json(g); }
      if (method === 'PUT' && /^\/api\/v1\/groups\/[^/]+$/.test(p)) { const g = state.groups.find(g => g.id === p.split('/').at(-1)); assert.equal(entry.if_match, JSON.stringify(String(g.revision))); Object.assign(g, entry.body, { revision: g.revision + 1 }); return json(g); }
      if (method === 'DELETE' && p.startsWith('/api/v1/groups/')) { state.groups = state.groups.filter(g => g.id !== p.split('/').at(-1)); return json({}); }
      if (method === 'PUT' && p.endsWith('/default-source')) { const g = state.groups.find(g => g.id === p.split('/')[4]); assert.equal(entry.if_match, JSON.stringify(String(g.revision))); g.default_source_id = entry.body.source_id; g.revision++; return json(g); }
      if (method === 'PUT' && p.endsWith('/selection')) { const r = state.sessions[0].selected_sources.line; assert.equal(entry.if_match, JSON.stringify(String(r.revision))); r.source_id = entry.body.source_id; r.revision++; return json({}); }
      if (method === 'PUT' && p.endsWith('/automatic')) { state.automatic = entry.body.automatic; return json({}); }
      if (method === 'PUT' && p.endsWith('/redundancy')) { assert.equal(entry.if_match, String(state.policy.revision)); state.policy = { ...entry.body, revision: state.policy.revision + 1 }; return json(state.policy); }
      if (method === 'PUT' && p === '/api/v1/calculations/config/draft') { assert.equal(entry.if_match, JSON.stringify(String(state.draft.revision))); if (entry.body.state_inputs) state.inputs = entry.body.state_inputs; state.draft = { ...state.draft, content: entry.body.content, revision: state.draft.revision + 1 }; return json(state.draft); }
      if (method === 'POST' && p === '/api/v1/calculations/config/validate') return json({ valid: state.validationValid, rule_count: 101, hash, problems: state.validationValid ? [] : [{ rule_index: 101, field: 'expression', message: '第101条表达式无效（隔离校验结果）' }] });
      if (method === 'POST' && p === '/api/v1/calculations/config/activate') { assert.equal(entry.if_match, JSON.stringify(String(state.draft.revision))); state.active++; return json(version()); }
      if (method === 'POST' && p === '/api/v1/calculations/config/deactivate') { assert.equal(entry.if_match, JSON.stringify(String(state.active))); state.active = 0; return json({}); }
      if (method === 'POST' && p === '/api/v1/calculations/config/import-lower') { assert.equal(entry.body.source_id, 'fixture-a'); state.draft.revision++; return json(state.draft); }
      if (method === 'POST' && /\/versions\/2\/restore$/.test(p)) { assert.equal(entry.if_match, JSON.stringify(String(state.active))); state.active++; return json(version()); }
      if (method === 'PUT' && p.endsWith('/operations/calculation-mode')) { const id = p.split('/')[4]; assert.equal(entry.if_match, JSON.stringify(state.configRevisions[id])); state.modes[id] = entry.body.mode; state.configRevisions[id] += '-next'; return json({ source_id: id, source_revision: 7, restart_required: true, configured_mode: entry.body.mode }); }
      assert.equal(method, 'GET', `Unhandled write ${method} ${p}`);
      if (p === '/healthz') return json({ ok: true, checks: { command_persistence: 'ok' } });
      if (p === '/api/v1/auth/session') return json({ authenticated: true, username: 'isolated-data-buttons' });
      if (p === '/api/v1/events') return route.fulfill({ contentType: 'text/event-stream', body: 'retry: 60000\n: isolated\n\n' });
      if (p === '/api/v1/overview') return json({ manager_state: 'Running', version: 'isolated-fixture', point_count: 51, data_quality: { good: 51, bad: 0, total: 51 } });
      if (p === '/api/v1/groups') return json(state.groups);
      if (p === '/api/v1/sources') return json(state.sources);
      if (p === '/api/v1/sessions') return json(state.sessions);
      if (p.endsWith('/redundancy')) return json({ policy: state.policy, health: state.sources.map(s => ({ source_id: s.id, healthy: true, reason: 'fixture' })), routes: { 'session-fixture': { ...state.sessions[0].selected_sources.line, automatic: state.automatic } }, comparison_state: 'Equal', compared_count: 51, skipped_count: 0, difference_count: 0, differences: [] });
      if (p.endsWith('/topology')) return json({ supported: true, source_id: p.split('/')[4], group_id: 'line', revision: 7, schema_version: 1, catalog_state: 'Ready', ports: [{ port_id: '/fixture/P0', devices: [{ device_id: '11', device_address: 11, name: '隔离站点11', group_id: 'line', point_count: 51 }] }] });
      if (p === '/api/v1/points') { const source = url.searchParams.get('route_source_id') || 'fixture-a'; return json(list(Array.from({ length: 51 }, (_, i) => ({ node_id: `INPUT_${i + 1}`, browse_name: `INPUT_${i + 1}`, group_id: 'line', node_class: 'Variable', data_type: 'Double', value: source === 'fixture-b' ? 2 : 1, status_code: 0, source_present: true, selected_source_id: source, port_id: '/fixture/P0', device_id: '11' })), url)); }
      if (p === '/api/v1/calculations/status') return json({ active_revision: state.active, rule_count: state.active ? 101 : 0, good_count: 101, bad_count: 0, config_hash: hash, default_route_revision: 1, last_evaluation_at: now, last_evaluation_duration_ms: 1 });
      if (p === '/api/v1/calculations/results') return json(list(Array.from({ length: 51 }, (_, i) => ({ node_id: `OUT_${i + 1}`, data_type: 'UInt32', expression: 'INPUT + 1', value: 2, status_code: 0, dependency_count: 1, config_revision: state.active, default_route_revision: 1, evaluated_at: now })), url));
      if (p === '/api/v1/calculations/config/draft') { if (state.draftGate) await state.draftGate.promise; return json(state.draft); }
      if (p === '/api/v1/calculations/config/versions') return json(list([version(), version(2, false)], url));
      if (p === '/api/v1/calculations/state-inputs') { let items = state.inputs.map(viewInput); if (url.searchParams.get('q')) items = items.filter(i => i.name.includes(url.searchParams.get('q'))); return json(list(items, url)); }
      if (p === '/api/v1/calculations/state-input-candidates') { const source = url.searchParams.get('source_id'); return json(list(Array.from({ length: 51 }, (_, i) => ({ ...target, source_id: source, device_id: String(11 + i), device_name: `隔离站点${11 + i}`, group_id: 'line', source_name: source, group_name: '隔离采集组' })), url)); }
      if (p.endsWith('/operations/capabilities')) return json({ source_id: p.split('/')[4], source_revision: 7, supported: true, schema_version: 1, features: ['calculation_mode', 'configuration'] });
      if (p.endsWith('/operations/status')) return json({ source_id: p.split('/')[4], source_revision: 7, revision: 'station-1', station_revision: 'station-1', ports: [], calculation: { active_mode: 'local', configured_mode: state.modes[p.split('/')[4]], rule_count: 101, config_hash: hash } });
      if (p.endsWith('/operations/config')) { const id = p.split('/')[4]; return json({ source_id: id, source_revision: 7, name: 'config.toml', revision: state.configRevisions[id], kind: 'toml', content: '[calculation]\nmode="local"', backups: [] }); }
      if (p === '/api/v1/commands') return json(list(Array.from({ length: 51 }, (_, i) => command(i + 1)), url));
      if (/^\/api\/v1\/commands\/cmd-\d+$/.test(p)) return json(detail(p.split('/').at(-1)));
      if (p === '/api/v1/lower-logs') return json({ items: [], total: 0, limit: Number(url.searchParams.get('limit') || 25), offset: 0, push_state: 'recent' });
      throw new Error(`Unhandled GET ${p}`);
    } catch (e) { fixtureErrors.push(e.stack); return route.abort(); }
  });
  const button = (name, scope = page) => scope.getByRole('button', { name, exact: true });
  const field = (name, scope = page) => scope.locator('label:has(> span:text-is(' + JSON.stringify(name) + ')) select');
  const text = value => page.getByText(value, { exact: false }).first();
  const goto = async (url, heading) => { await page.goto(base + '/#/' + url); if (heading) await page.getByRole('heading', { name: heading, exact: true }).waitFor(); };
  const requested = async (method, p, action) => { const n = apiCount(method, p); await action(); await page.waitForFunction(() => true); for (let i = 0; i < 100 && apiCount(method, p) === n; i++) await page.waitForTimeout(25); assert.ok(apiCount(method, p) > n, `${method} ${p} was not requested`); };
  const step = async (id, label, expected, fn) => { const r = { id, label, expected, status: 'running', request_start: requests.length }; checks.push(r); currentStep = id; try { await fn(); r.status = 'passed'; r.actual = expected; } catch (e) { r.status = 'failed'; r.actual = String(e); fs.writeFileSync(path.join(output, `${id}-failure.txt`), await page.locator('body').innerText()); await page.screenshot({ path: path.join(output, `${id}-failure.png`), fullPage: true }).catch(() => {}); throw e; } finally { r.requests = requests.slice(r.request_start); delete r.request_start; fs.writeFileSync(path.join(output, 'checks.json'), JSON.stringify(checks, null, 2)); } };
  const section = async (name, fn) => { if(process.env.RCD_BROWSER_SECTION && process.env.RCD_BROWSER_SECTION!==name)return; try { await fn(); } catch (e) { console.error(name, e.message); } finally { inventories.push({ section: name, url: page.url(), visible_buttons: await page.getByRole('button').evaluateAll(es => es.filter(e => e.getClientRects().length).map(e => ({ label: e.getAttribute('aria-label') || e.textContent.trim(), disabled: e.disabled }))) }); } };
  const nativeConfirm = async (accept, fn) => { page.once('dialog', d => accept ? d.accept() : d.dismiss()); await fn(); };
  const download = async fn => { const event = page.waitForEvent('download'); await fn(); const file = await event; assert.equal(await file.failure(), null); return file; };
  try {
    await section('editor-loading', async () => {
      await step('C15', '编辑器未就绪时的插入按钮', '草稿/编辑器加载期间禁用，载入后插入到明确光标位置', async () => {
        let release; const gate = new Promise(resolve => { release = resolve; }); state.draftGate = { promise: gate };
        try {
          await goto('calculations?tab=config&insert=9TEST_COM1', '计算中心'); await page.reload();
          const insert = button('插入 9TEST_COM1'); await insert.waitFor();
          const disabled = await insert.isDisabled();
          if (!disabled) await insert.click();
          release(); state.draftGate = null;
          const editor = page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }); await editor.waitFor();
          if (!disabled) {
            assert.ok(!(await editor.inputValue()).includes('9TEST_COM1'), 'Unexpected inserted data while draft unavailable');
            throw new Error('草稿加载中插入按钮仍可点击，点击被静默丢弃：编辑器载入后没有插入值');
          }
          await editor.focus(); await editor.evaluate(element => { const at = element.value.indexOf('INPUT'); element.setSelectionRange(at, at + 5); });
          await insert.click(); assert.ok((await editor.inputValue()).includes('9TEST_COM1'));
          await nativeConfirm(true, () => button('重新载入服务器草稿').click());
        } finally { release(); state.draftGate = null; }
      });
    });
    await section('groups', async () => {
      await goto('groups', '分组与选源');
      await step('G01', '刷新', '重新请求组、来源与Session', () => requested('GET', '/api/v1/groups', () => button('刷新').click()));
      await step('G02', '新建分组→取消', '对话框打开，取消不提交', async () => { const n = apiCount('POST', '/api/v1/groups'); await button('新建分组').click(); const d = page.getByRole('dialog', { name: '新建分组', exact: true }); await button('取消', d).click(); assert.equal(apiCount('POST', '/api/v1/groups'), n); });
      await step('G03', '新建分组→保存', '合法ID可提交并显示新组', async () => { await button('新建分组').click(); const d = page.getByRole('dialog', { name: '新建分组', exact: true }); assert.ok(await button('保存', d).isDisabled()); await d.getByLabel('Group ID', { exact: true }).fill('button-temp'); await d.getByLabel('显示名称', { exact: true }).fill('按钮临时组'); await requested('POST', '/api/v1/groups', () => button('保存', d).click()); await text('按钮临时组').first().waitFor(); });
      await step('G04', '编辑→冲突→重试保存', '409显示且输入保留；重试使用固定revision保存', async () => { await button('编辑 button-temp').click(); const d = page.getByRole('dialog', { name: '编辑分组', exact: true }); await d.getByLabel('显示名称', { exact: true }).fill('修改后临时组'); state.failNext = { path: '/api/v1/groups/button-temp', status: 409, message: '隔离revision冲突' }; await button('保存', d).click(); await text('隔离revision冲突').waitFor(); assert.equal(await d.getByLabel('显示名称', { exact: true }).inputValue(), '修改后临时组'); await button('保存', d).click(); await text('修改后临时组').first().waitFor(); });
      await step('G05', '删除→取消/确认删除', '取消不DELETE，确认只删临时组', async () => { await button('删除 button-temp').click(); let d = page.getByRole('dialog', { name: '删除分组', exact: true }); const n = apiCount('DELETE', '/api/v1/groups/button-temp'); await button('取消', d).click(); assert.equal(apiCount('DELETE', '/api/v1/groups/button-temp'), n); await button('删除 button-temp').click(); d = page.getByRole('dialog', { name: '删除分组', exact: true }); await requested('DELETE', '/api/v1/groups/button-temp', () => button('确认删除', d).click()); await d.waitFor({ state: 'hidden' }); });
      await step('G06', '无Session切源保护', '未明确选择Session时切源禁用', async () => { await field('当前查看会话').selectOption(''); assert.ok(await button('切源').isDisabled()); });
      await step('G07', 'Session切源→取消/确认', '取消无PUT；确认带revision且只改固定Session', async () => { await field('当前查看会话').selectOption('session-fixture'); await button('切源').click(); let d = page.getByRole('dialog', { name: '切换整逻辑设备组', exact: true }); assert.ok(await button('确认切换', d).isDisabled()); await button('取消', d).click(); await button('切源').click(); d = page.getByRole('dialog', { name: '切换整逻辑设备组', exact: true }); await d.getByText('确认已核对目标下级状态', { exact: true }).click(); await requested('PUT', '/api/v1/sessions/session-fixture/groups/line/selection', () => button('确认切换', d).click()); await d.waitFor({ state: 'hidden' }); assert.equal(state.sessions[0].selected_sources.line.source_id, 'fixture-b'); assert.equal(state.groups[0].default_source_id, 'fixture-a'); });
      await step('G08', '详情与默认源设置', '详情打开；默认源另需确认，现有Session不随之变化', async () => { await button('查看 line').click(); await button('设置新 Session 默认源').click(); const d = page.getByRole('dialog', { name: '设置逻辑组默认数据源', exact: true }); await d.getByText('确认已核对目标下级状态', { exact: true }).click(); await requested('PUT', '/api/v1/groups/line/default-source', () => button('确认设置', d).click()); await d.waitFor({ state: 'hidden' }); await button('关闭详情').click(); });
      await step('G09', '自动切源策略候选增删与保存', '未确认禁用保存，增删候选与确认保存符合请求', async () => { await button('自动切源 / 差异告警').click(); const d = page.getByRole('dialog'); await button('保存策略', d).waitFor(); assert.ok(await button('保存策略', d).isDisabled()); await button('移除', d).last().click(); await button('添加候选来源', d).click(); await d.getByLabel('开启本组自动切源（新 Session 默认参与，已有 Session 单独设置）', { exact: true }).check(); await d.getByLabel('已确认本组物理设备对应关系，以及自动切源对后续控制命令和计算的影响', { exact: true }).check(); await requested('PUT', '/api/v1/groups/line/redundancy', () => button('保存策略', d).click()); await text('策略已保存；在线 Session 的参与方式请在下方逐个设置。').waitFor(); await requested('PUT', '/api/v1/sessions/session-fixture/groups/line/automatic', () => d.getByLabel('session-fixture 参与方式').selectOption('auto')); await button('关闭弹窗', d).click(); });
      await step('G10', '详情→点位质量', '导航到当前组及固定Session的点位视图', async () => { await button('查看 line').click(); await button('查看点位质量').click(); await page.waitForURL(u => u.hash.includes('/points?') && u.hash.includes('session=session-fixture')); });
    });
    await section('points', async () => {
      await goto('points', '点位浏览');
      await step('P01', '搜索/刷新/分页/跳转', '查询参数、当前页与返回结果对应', async () => { await page.getByPlaceholder('搜索 Node ID 或 BrowseName').fill('INPUT'); await requested('GET', '/api/v1/points', () => button('搜索').click()); await requested('GET', '/api/v1/points', () => button('刷新').click()); await button('下一页').click(); await page.getByText(/2\s*\/\s*2\s*页/).first().waitFor(); await button('上一页').click(); await page.getByText(/1\s*\/\s*2\s*页/).first().waitFor(); await page.getByLabel('跳转页码').fill('2'); await button('跳转').click(); await page.getByText(/2\s*\/\s*2\s*页/).first().waitFor(); await page.getByLabel('每页条数').selectOption('25'); await page.getByText(/1\s*\/\s*3\s*页/).first().waitFor(); });
      await step('P02', '来源/拓扑/串口/站点筛选', '真实请求带目录来源、串口、站点及诊断路由，未修改选源', async () => { await field('逻辑组').selectOption('line'); await field('目录成员').selectOption('fixture-a'); await field('串口').selectOption('/fixture/P0'); await field('设备').selectOption('11'); await field('查看方式').selectOption('source'); await field('来源').selectOption('fixture-b'); await button('刷新').click(); assert.ok(requests.some(r => r.path === '/api/v1/points' && r.query.includes('device_id=11') && r.query.includes('route_source_id=fixture-b'))); });
      await step('P03', '双来源对比', '两路查询相同并集目录，值差异标为不同，质量筛选禁用', async () => { await page.getByLabel('双来源对比', { exact: true }).check(); await field('左侧').selectOption('fixture-a'); await field('右侧').selectOption('fixture-b'); await text('不同').first().waitFor(); assert.ok(await field('质量').isDisabled()); });
      await step('P04', '导出对比左来源筛选结果', '实际触发CSV下载，保留当前筛选与左来源', async () => { await download(() => page.getByRole('link', { name: '导出 fixture-a 筛选结果', exact: true }).click()); assert.ok(requests.some(r => r.path === '/api/v1/points/export' && r.query.includes('route_source_id=fixture-a'))); });
    });
    await section('calculation-results', async () => {
      await goto('calculations', '计算中心');
      await step('C01', '结果搜索/刷新/清空筛选', '查询包含条件，清空恢复未过滤视图', async () => { await page.getByPlaceholder('搜索 KKS、表达式或错误').fill('OUT'); await button('搜索').click(); await field('数据类型').selectOption('UInt32'); await requested('GET', '/api/v1/calculations/results', () => button('刷新').click()); await button('清空筛选').click(); assert.ok(!page.url().includes('q=OUT')); });
      await step('C02', '结果分页与CSV导出', '下一页/上一页/跳转生效且可下载', async () => { await button('下一页').click(); await page.getByText(/2\s*\/\s*2\s*页/).first().waitFor(); await button('上一页').click(); await page.getByText(/1\s*\/\s*2\s*页/).first().waitFor(); await page.getByLabel('跳转页码').fill('2'); await button('跳转').click(); await page.getByText(/2\s*\/\s*2\s*页/).first().waitFor(); await download(() => page.getByRole('link', { name: '导出筛选结果', exact: true }).click()); });
      await step('C03', '展开依赖及状态输入链接', '依赖请求按该规则查询，链接带状态变量筛选', async () => { await page.getByText('1 个依赖 · 查看状态输入', { exact: true }).first().click(); await page.getByRole('link', { name: '9TEST_COM1', exact: true }).first().click(); await page.waitForURL(u => u.hash.includes('state_q=9TEST_COM1')); });
    });
    await section('calculation-config', async () => {
      await goto('calculations?tab=config', '计算中心');
      await step('C04', '规则分段前后切换', '101条规则分为两段，切换不改草稿', async () => { await button('下一段').click(); await page.getByLabel('中央计算 TOML 编辑器，规则 101 至 101', { exact: true }).waitFor(); await button('上一段').click(); await page.getByLabel('中央计算 TOML 编辑器，规则 1 至 100', { exact: true }).waitFor(); });
      await step('C05', '导出当前文本', '实际下载完整TOML而非当前分段', async () => { const d = await download(() => button('导出当前文本').click()); const file = await d.path(); assert.ok(fs.readFileSync(file, 'utf8').includes('OUT_101')); });
      await step('C06', '校验错误与按规则定位', '无效报告显示且点击跳到第101条，不能激活', async () => { state.validationValid = false; await button('校验当前内容').click(); const issue = page.getByRole('button', { name: /第101条表达式无效/ }); await issue.click(); await page.getByLabel('中央计算 TOML 编辑器，规则 101 至 101', { exact: true }).waitFor(); assert.ok(await button('激活中央版本').isDisabled()); });
      await step('C07', '修改→保存冲突→保留→成功保存', '409保留未保存文本；成功后须重新校验才能激活', async () => { await button('上一段').click(); const editor = page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }); await editor.fill((await editor.inputValue()) + '\n# button edit\n'); state.failNext = { path: '/api/v1/calculations/config/draft', status: 409, message: '隔离草稿revision冲突' }; await button('保存草稿').click(); await text('隔离草稿revision冲突').waitFor(); assert.ok((await editor.inputValue()).includes('# button edit')); await button('保存草稿').click(); await text('草稿已保存；请校验后再激活，活动版本尚未改变。').waitFor(); assert.ok(await button('激活中央版本').isDisabled()); });
      await step('C08', '校验与激活', '保存后校验通过，确认带草稿revision激活', async () => { state.validationValid = true; await button('校验当前内容').click(); await page.locator('.calculation-valid').waitFor(); await requested('POST', '/api/v1/calculations/config/activate', () => button('激活中央版本').click()); await text('中央计算配置已热激活。').waitFor(); });
      await step('C09', '重新载入草稿的取消/确认', '取消保留输入，确认恢复服务器保存版本', async () => { const editor = page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }); await editor.fill((await editor.inputValue()) + '\n# discard me\n'); await nativeConfirm(false, () => button('重新载入服务器草稿').click()); assert.ok((await editor.inputValue()).includes('discard me')); await nativeConfirm(true, () => button('重新载入服务器草稿').click()); await text('已载入服务器草稿').waitFor(); assert.ok(!(await page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }).inputValue()).includes('discard me')); });
      await step('C10', '本地文件导入取消/确认', '取消不替换，确认只替换编辑区，不激活', async () => { const old = await page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }).inputValue(); const input = page.locator('input[type=file]'); await nativeConfirm(false, () => input.setInputFiles({ name: 'calc.toml', mimeType: 'text/plain', buffer: Buffer.from('# imported\n' + initialContent) })); assert.equal(await page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }).inputValue(), old); await nativeConfirm(true, () => input.setInputFiles({ name: 'calc.toml', mimeType: 'text/plain', buffer: Buffer.from('# imported\n' + initialContent) })); await page.waitForFunction(() => document.querySelector('.calculation-editor')?.value.startsWith('# imported')); assert.ok(await button('激活中央版本').isDisabled()); });
      await step('C11', '从下级导入取消/离线503/成功', '取消无请求；失败保留编辑内容；成功仅更新草稿', async () => { await field('从下级导入').selectOption('fixture-a'); const n = apiCount('POST', '/api/v1/calculations/config/import-lower'); await nativeConfirm(false, () => button('读取下级').click()); assert.equal(apiCount('POST', '/api/v1/calculations/config/import-lower'), n); state.failNext = { path: '/api/v1/calculations/config/import-lower', status: 503, message: '隔离下级离线' }; await nativeConfirm(true, () => button('读取下级').click()); await text('隔离下级离线').waitFor(); assert.ok((await page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }).inputValue()).startsWith('# imported')); await nativeConfirm(true, () => button('读取下级').click()); await text('已从 fixture-a 导入 calc.toml 到草稿；请校验后再激活。').waitFor(); });
      await step('C12', '停用中央计算取消/确认', '取消不提交；确认带活动revision停用', async () => { const n = apiCount('POST', '/api/v1/calculations/config/deactivate'); await nativeConfirm(false, () => button('停用中央计算').click()); assert.equal(apiCount('POST', '/api/v1/calculations/config/deactivate'), n); await nativeConfirm(true, () => button('停用中央计算').click()); for (let i = 0; i < 50 && state.active; i++) await page.waitForTimeout(50); assert.equal(state.active, 0); });
    });
    await section('versions-modes', async () => {
      state.active = 3; await goto('calculations?tab=versions', '计算中心'); await page.reload();
      await step('C13', '历史恢复取消/冲突/确认', '二次确认，409不伪装成功，明确重试后复制为新活动版本', async () => { await button('回滚为新版本').last().click(); await button('取消').click(); await button('回滚为新版本').last().click(); state.failNext = { path: '/api/v1/calculations/config/versions/2/restore', status: 409, message: '隔离活动版本冲突' }; await button('确认复制并激活').click(); await text('隔离活动版本冲突').waitFor(); await requested('POST', '/api/v1/calculations/config/versions/2/restore', () => button('确认复制并激活').click()); await button('确认复制并激活').waitFor({ state: 'hidden' }); });
      await step('C14', '下级模式单台与批量', '仅保存配置模式，不调用任何进程重启API', async () => { await button('下级模式').click(); const rows = page.locator('tbody tr'); await button('设为管理端计算', rows.first()).click(); await page.getByText('已保存为管理端计算，尚未重启，下级当前运行模式不变。', { exact: true }).first().waitFor(); await button('设为下级本地计算', rows.first()).click(); await button('选择全部可用下级').click(); await button('取消全选').click(); await button('选择全部可用下级').click(); await button('批量设为管理端计算').click(); for (let i = 0; i < 100 && Object.values(state.modes).some(x => x !== 'manager'); i++) await page.waitForTimeout(30); assert.deepEqual(Object.values(state.modes), ['manager', 'manager']); await button('选择全部可用下级').click(); await button('批量设为下级本地计算').click(); for (let i = 0; i < 100 && Object.values(state.modes).some(x => x !== 'local'); i++) await page.waitForTimeout(30); assert.deepEqual(Object.values(state.modes), ['local', 'local']); assert.ok(!requests.some(r => /process\/(start|stop|restart)|process\/actions/.test(r.path))); });
    });
    await section('state-inputs', async () => {
      await goto('calculations?tab=state-inputs', '计算中心');
      await step('S01', '状态筛选/清空/刷新', '显示条件写入查询并可恢复，刷新重新取草稿', async () => { await page.getByLabel('搜索状态变量').fill('9TEST'); await button('搜索').click(); await page.getByLabel('筛选取源模式').selectOption('fixed'); await page.getByLabel('筛选实际来源').selectOption('fixture-a'); await page.getByLabel('筛选状态').selectOption('1'); await button('清空筛选').click(); assert.equal(await page.getByLabel('搜索状态变量').inputValue(), ''); await requested('GET', '/api/v1/calculations/config/draft', () => button('刷新').click()); });
      await step('S02', '复制状态变量名', '实际剪贴板为完整变量名', async () => { await button('复制变量名').first().click(); await text('变量名已复制').waitFor(); assert.equal(await page.evaluate(() => navigator.clipboard.readText()), '9TEST_COM1'); });
      await step('S03', '新增→取消', '取消关闭编辑器且不写草稿', async () => { const n = apiCount('PUT', '/api/v1/calculations/config/draft'); await button('新增状态输入').click(); await page.getByLabel('变量名').fill('9NEW_COM'); await button('取消', page.getByRole('region', { name: '状态输入配置' })).click(); assert.equal(apiCount('PUT', '/api/v1/calculations/config/draft'), n); });
      await step('S04', '新增状态、候选分页与同站匹配', '缺映射/未确认禁用保存，候选可翻页并匹配其他来源', async () => { await button('新增状态输入').click(); const editor = page.getByRole('region', { name: '状态输入配置' }); await page.getByLabel('变量名', { exact: true }).fill('9NEW_COM'); assert.ok(await button('保存草稿', editor).isDisabled()); const picker = editor.locator('.state-target-row').first(); await button('下一批', picker).click(); await page.getByLabel('站点 fixture-a', { exact: true }).selectOption(JSON.stringify(['/fixture/P0', '61'])); await button('上一批', picker).click(); await page.getByLabel('站点 fixture-a', { exact: true }).selectOption(JSON.stringify(['/fixture/P0', '11'])); await button('按已选站点匹配其他来源').click(); await text('已匹配同名串口和站点，请核对后保存。').waitFor(); await editor.getByLabel('我确认保存时规范化草稿 TOML 排版并移除注释，保留现有规则字段值。').check(); await requested('PUT', '/api/v1/calculations/config/draft', () => button('保存草稿', editor).click()); await text('草稿已保存，尚未生效。请校验并激活。').waitFor(); assert.ok(state.inputs.some(i => i.name === '9NEW_COM' && i.targets.length === 2)); });
      await step('S05', '编辑状态固定来源并保存', '编辑使用完整草稿CAS，固定来源仅保留所选目标', async () => { const row = page.locator('tbody tr').filter({ hasText: '9NEW_COM' }); await button('编辑', row).click(); const editor = page.getByRole('region', { name: '状态输入配置' }); await page.getByLabel('取源模式', { exact: true }).selectOption('fixed'); await page.getByLabel('下级来源', { exact: true }).selectOption('fixture-b'); await page.getByLabel('站点 fixture-b', { exact: true }).selectOption(JSON.stringify(['/fixture/P0', '11'])); await editor.getByLabel('我确认保存时规范化草稿 TOML 排版并移除注释，保留现有规则字段值。').check(); await button('保存草稿', editor).click(); await text('草稿已保存，尚未生效。请校验并激活。').waitFor(); assert.equal(state.inputs.find(i => i.name === '9NEW_COM').mode, 'fixed'); });
      await step('S06', '状态删除取消/确认', '取消保留；确认仅从草稿移除，不直接改活动配置', async () => { const row = page.locator('tbody tr').filter({ hasText: '9NEW_COM' }); await button('编辑', row).click(); const editor = page.getByRole('region', { name: '状态输入配置' }); await editor.getByLabel('我确认保存时规范化草稿 TOML 排版并移除注释，保留现有规则字段值。').check(); const oldActive = state.active; await nativeConfirm(false, () => button('从草稿删除', editor).click()); assert.ok(state.inputs.some(i => i.name === '9NEW_COM')); await nativeConfirm(true, () => button('从草稿删除', editor).click()); await editor.waitFor({ state: 'hidden' }); assert.ok(!state.inputs.some(i => i.name === '9NEW_COM')); assert.equal(state.active, oldActive); });
      await step('S07', '插入公式与规则编辑入口', '链接带原变量，点击插入仅修改编辑器', async () => { await page.getByRole('link', { name: '插入公式', exact: true }).first().click(); const editor = page.getByRole('textbox', { name: /中央计算 TOML 编辑器/ }); await editor.waitFor(); await editor.focus(); await editor.evaluate(element => { const at = element.value.indexOf('INPUT'); element.setSelectionRange(at, at + 5); }); await button('插入 9TEST_COM1').click(); assert.ok((await editor.inputValue()).includes('9TEST_COM1')); await nativeConfirm(true, () => button('重新载入服务器草稿').click()); });
    });
    await section('commands', async () => {
      await goto('commands', '命令记录');
      await step('D01', '命令搜索、筛选与刷新', '搜索来源/组/状态对应请求，刷新不发送命令', async () => { await page.getByPlaceholder('搜索命令、来源、端口或 Session').fill('P0'); await button('搜索').click(); await field('分组').selectOption('line'); await field('来源').selectOption('fixture-a'); await field('结果').selectOption('TimedOut'); await requested('GET', '/api/v1/commands', () => button('刷新').click()); });
      await step('D02', '执行过程与关闭', '展示迟到ACK不改原超时结论，关闭移除抽屉', async () => { await button('执行过程').first().click(); await page.getByText('管理端原请求已超时；随后确认下级收到 ACK。原超时结果保留。', { exact: true }).waitFor(); await button('关闭详情').click(); await page.getByRole('heading', { name: '命令执行过程', exact: true }).waitFor({ state: 'hidden' }); });
      await step('D03', '复制Session ID', '剪贴板是完整Session ID', async () => { await button('复制 Session ID').first().click(); assert.equal(await page.evaluate(() => navigator.clipboard.readText()), 'session-fixture'); });
      await step('D04', '命令分页与导出', '翻页、跳转及CSV下载保留当前筛选', async () => { const paging = page.locator('.pagination').first(); await button('下一页', paging).click(); await paging.getByText('2 / 2 页', { exact: true }).waitFor(); await button('上一页', paging).click(); await paging.getByText(/1\s*\/\s*2\s*页/).first().waitFor(); await paging.getByLabel('跳转页码').fill('2'); await button('跳转', paging).click(); await download(() => page.getByRole('link', { name: '导出筛选结果', exact: true }).click()); });
      await step('D05', '独立发送明细刷新与筛选', '只读下级日志请求按次数与来源过滤', async () => { const panel = page.getByRole('region', { name: '串口发送明细' }); await field('发送情况', panel).selectOption('three'); await field('明细来源', panel).selectOption('fixture-b'); await requested('GET', '/api/v1/lower-logs', () => button('刷新发送明细', panel).click()); assert.ok(requests.some(r => r.path === '/api/v1/lower-logs' && r.query.includes('source_id=fixture-b') && r.query.includes('command_attempts=three'))); });
    });
  } finally {
    const report = { passed: checks.length > 0 && checks.every(c => c.status === 'passed') && errors.length === 0 && fixtureErrors.length === 0, fixtures: true, real_device_acceptance: false, live_business_writes: 0, checks, inventories, requests, clicked, page_errors: errors, fixture_errors: fixtureErrors };
    fs.writeFileSync(path.join(output, 'result.json'), JSON.stringify(report, null, 2));
    console.log(JSON.stringify({ passed: report.passed, passed_checks: checks.filter(c => c.status === 'passed').length, total_checks: checks.length, failures: checks.filter(c => c.status !== 'passed').map(c => ({ id: c.id, actual: c.actual })), page_errors: errors, fixture_errors: fixtureErrors }));
    await context.close(); await browser.close(); await new Promise(r => staticServer.close(r));
    if (!report.passed) process.exitCode = 1;
  }
})().catch(e => { console.error(e); staticServer.close(); process.exitCode = 1; });
