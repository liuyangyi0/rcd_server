// Run on 46. Real built UI, deterministic in-memory API contracts only.
// No production endpoint, serial device, Agent or SSH operation is reachable.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const http = require('node:http');
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');
const dist = path.resolve(__dirname, '../../manager/web/dist');
const output = process.env.RCD_BROWSER_OUTPUT;
const areas = new Set((process.env.RCD_BROWSER_AREAS || 'configuration,acquisition,process,logs,versions,alarms,logging-level').split(','));
assert.ok(output && path.isAbsolute(output) && !fs.existsSync(output), 'new absolute output required');
assert.ok(fs.existsSync(path.join(dist, 'index.html')), 'use built assets on 46');
const checks = [], requests = [], errors = [], blocked = [], clicks = [];
const now = '2026-10-28T06:00:00Z';
const identity = { source_id: 'button-fixture', source_revision: 7 };
const group = { id: 'button-line', name: '按钮隔离组', default_source_id: identity.source_id, revision: 3 };
const source = { id: identity.source_id, name: '按钮隔离来源', group_id: group.id, available_group_ids: [group.id], endpoint: 'opc.tcp://button-fixture.invalid:4841', enabled: true, revision: 7, security_mode: 'None', security_policy: 'None', has_password: false, connection_state: 'Connected', catalog_state: 'Ready', session_state: 'Active', subscription_state: 'Active', reconnect_count: 0, monitored_count: 1, total_points: 1, good_points: 1, bad_points: 0 };
const prefix = '/api/v1/sources/' + identity.source_id;
const ops = prefix + '/operations';
function fixture() {
  return {
    config: { ...identity, name: 'config.toml', kind: 'toml', revision: 'file-1', active_revision: 'file-1', restart_required: false, size_bytes: 47, content: '# preserved\n[settings]\ncommand_interval_ms = 0\n', backups: [{ id: 'backup-1', created_at: now, size_bytes: 39 }] },
    prepareFailure: false, configConflict: false, sourceOnline: true,
    acquisition: { ...identity, schema_version: 1, revision: 'acq-1', station_revision: 'station-1', status: 'Applied', ports: [{ port_id: '/fixture/PORT0', port_name: '隔离串口', enabled: true, applied_enabled: true, open: true, pending_commands: 0, control_pending: false, devices: [{ device_id: '11', name: '隔离站11', read_enabled: true, applied_read_enabled: true, communication_ok: true, configured_module_type: 'domestic', detected_module_type: 'domestic', communication_module_version: 'V1.4', plc_version: 'V0.5', version_state: 'success', last_data_at: now }] }] },
    acquisitionConflict: false, versionConflict: false, queryFailure: false,
    binding: { ...identity, revision: 1, agent_url: 'http://button-agent.invalid:8090', instance_id: 'button-agent' },
    process: { ...identity, binding_revision: 1, schema_version: 1, instance_id: 'button-agent', revision: 'proc-1', state: 'running', desired_state: 'running', pid: 101, lifecycle_supported: true, gateway_instance_id: 'button-gateway', manual_stopped: false, executable: '/fixture/rcd_server', work_dir: '/fixture', maintenance_enabled: true },
    processFailure: false, bindingConflict: false, actionReplyLost: false, jobs: {},
    alarm: { id: 1, source_id: identity.source_id, kind: 'source.connection', severity: 'Warning', state: 'Open', message: '隔离OPC连接告警', occurrences: 2, revision: 1, opened_at: now, updated_at: now },
    alarmConflict: false, silenceFailure: false,
    logGeneration: 'log-1', logFailure: '', loggingConflict: false, loggingFailure: false,
    logging: { ...identity, active_level: 'info', active_spec: 'info', configured_level: 'info', configured_spec: 'info', config_revision: 'file-1', restart_required: false, environment_override: false, serial_frame_logs: false, http_push_enabled: true, http_push_source_id: identity.source_id },
  };
}
const server = http.createServer((req, res) => {
  const p = new URL(req.url, 'http://localhost').pathname;
  if (!['GET', 'HEAD'].includes(req.method) || p.startsWith('/api/')) { blocked.push({ method: req.method, path: p, reason: 'escaped fixture routing' }); res.writeHead(405).end(); return; }
  const candidate = path.resolve(dist, '.' + p);
  if (candidate !== dist && !candidate.startsWith(dist + path.sep)) { res.writeHead(403).end(); return; }
  const file = fs.existsSync(candidate) && fs.statSync(candidate).isFile() ? candidate : path.join(dist, 'index.html');
  res.writeHead(200, { 'Cache-Control': 'no-store', 'Content-Type': { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.jpg': 'image/jpeg' }[path.extname(file)] || 'application/octet-stream' });
  fs.createReadStream(file).pipe(res);
});
const count = (method, p) => requests.filter(r => r.method === method && r.path === p).length;
async function until(check, label) { for (let i = 0; i < 100; i++) { if (await check()) return; await new Promise(r => setTimeout(r, 100)); } throw new Error('timed out: ' + label); }
async function step(area, button, expected, action, verify) {
  const row = { area, button, expected, result: 'running', fixtures: true };
  checks.push(row);
  row.available_buttons = await activePage.getByRole('button').evaluateAll(buttons => buttons.map(b => ({ text: b.getAttribute('aria-label') || b.textContent.trim(), disabled: b.disabled })));
  try { await action(); const observation = await verify(); row.actual = observation || expected; row.result = 'passed'; }
  catch (e) { row.result = 'failed'; row.actual = String(e.message); throw e; }
}
async function download(page, button) { const event = page.waitForEvent('download'); await button.click(); const file = await event; const destination = path.join(output, `${checks.length}-${file.suggestedFilename()}`); await file.saveAs(destination); return fs.readFileSync(destination, 'utf8'); }
let browser, base, activePage;
async function openFixture() {
  const state = fixture(); const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: 'zh-CN', serviceWorkers: 'block' });
  const page = await context.newPage(); activePage = page; page.setDefaultTimeout(12000);
  await context.exposeBinding('__recordButtonClick', (_scope, item) => clicks.push({ case: checks.length, ...item }));
  await context.addInitScript(() => document.addEventListener('click', event => {
    const element = event.target instanceof Element ? event.target.closest('button,summary') : null;
    if (element) void window.__recordButtonClick({ text: element.getAttribute('aria-label') || element.textContent.trim(), element: element.tagName.toLowerCase() });
  }, true));
  page.on('pageerror', e => errors.push(e.message));
  await context.route('**/*', async route => {
    const request = route.request(), url = new URL(request.url()), p = url.pathname, method = request.method();
    if (url.origin !== base) { blocked.push({ method, path: url.href }); return route.abort(); }
    if (!p.startsWith('/api/')) return route.continue();
    const row = { method, path: p, query: Object.fromEntries(url.searchParams), headers: { if_match: request.headers()['if-match'] } };
    if (!['GET', 'HEAD'].includes(method)) row.body = request.postDataJSON(); requests.push(row);
    const json = (v, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(v) });
    const fail = (message, status = 409, code = 'revision_conflict') => json({ error: { code, message } }, status);
    try {
      const port = state.acquisition.ports[0], device = port.devices[0];
      if (method === 'POST' && p === ops + '/config/prepare') {
        if (state.prepareFailure) return fail('隔离参数暂不可用', 503, 'unavailable');
        let content = row.body.content;
        for (const e of row.body.edits) { assert.deepEqual(e.path, ['settings', 'command_interval_ms']); content = content.replace(/command_interval_ms\s*=\s*\d+/, 'command_interval_ms = ' + e.value); }
        return json({ ...identity, content, fields: [{ path: ['settings', 'command_interval_ms'], key: 'settings.command_interval_ms', label: '控制命令最小间隔(ms)', hint: '0..60000 ms', kind: 'integer', value: Number(/command_interval_ms\s*=\s*(\d+)/.exec(content)?.[1] || 0), options: [], inherited: false, readonly: false }] });
      }
      if (method === 'POST' && p === ops + '/config/validate') return json({ valid: !row.body.content.includes('INVALID'), errors: row.body.content.includes('INVALID') ? ['隔离配置错误'] : [], warnings: row.body.content.includes('WARN_ONLY') ? ['隔离点表越界提示，不阻止保存'] : [], restart_required: true });
      if (method === 'PUT' && p === ops + '/config') {
        assert.equal(row.body.source_revision, 7); assert.equal(row.headers.if_match, JSON.stringify(state.config.revision));
        if (state.configConflict) { state.configConflict = false; state.config = { ...state.config, content: '# external change\n[settings]\ncommand_interval_ms = 30\n', revision: 'file-external' }; return fail('文件版本冲突'); }
        state.config = { ...state.config, content: row.body.content, revision: 'file-' + (count('PUT', p) + 1), restart_required: true }; return json(state.config);
      }
      if (method === 'PUT' && (p === ops + '/port' || p === ops + '/device-read')) {
        assert.equal(row.body.source_revision, 7); assert.equal(row.headers.if_match, JSON.stringify(state.acquisition.revision));
        if (state.acquisitionConflict) { state.acquisitionConflict = false; return fail('隔离采集版本冲突'); }
        if (p.endsWith('/port')) { port.enabled = port.applied_enabled = port.open = row.body.enabled; }
        else { device.read_enabled = device.applied_read_enabled = row.body.enabled; }
        state.acquisition.revision = 'acq-' + (count('PUT', ops + '/port') + count('PUT', ops + '/device-read') + 1); return json(state.acquisition);
      }
      if ((method === 'PUT' && p === ops + '/device-module-type') || (method === 'POST' && p === ops + '/device-version/query')) {
        assert.equal(row.headers.if_match, JSON.stringify(state.acquisition.station_revision)); assert.equal(row.body.source_revision, 7);
        if (state.versionConflict) { state.versionConflict = false; return fail('隔离站点版本冲突'); }
        if (p.endsWith('device-module-type')) device.configured_module_type = row.body.module_type;
        else if (state.queryFailure) { device.last_version_error = '隔离硬件等待超时'; device.version_state = 'failed'; device.stale = true; }
        else { device.version_state = 'success'; device.last_version_error = ''; device.stale = false; }
        state.acquisition.station_revision = 'station-' + (count('PUT', ops + '/device-module-type') + count('POST', ops + '/device-version/query') + 1); return json(state.acquisition);
      }
      if (method === 'PUT' && p === prefix + '/process/binding') {
        assert.equal(row.headers.if_match, JSON.stringify(String(state.binding.revision)));
        if (state.bindingConflict) { state.bindingConflict = false; return fail('隔离绑定冲突'); }
        state.binding = { ...state.binding, agent_url: row.body.agent_url, instance_id: row.body.instance_id, revision: state.binding.revision + 1 }; state.process.binding_revision = state.binding.revision; state.process.instance_id = state.binding.instance_id; return json(state.binding);
      }
      if (method === 'POST' && p === prefix + '/process/actions') {
        assert.equal(row.headers.if_match, JSON.stringify(state.process.revision)); assert.equal(row.body.source_revision, 7); assert.equal(row.body.binding_revision, state.binding.revision);
        const action = row.body.action; state.process.state = action === 'stop' ? 'stopped' : 'running'; state.process.desired_state = state.process.state; state.process.manual_stopped = action === 'stop'; state.process.pid = action === 'stop' ? undefined : 101; state.process.revision = 'proc-' + (count('POST', p) + 1);
        const job = { ...identity, binding_revision: state.binding.revision, request_id: row.body.request_id, instance_id: state.binding.instance_id, action, state: state.actionReplyLost ? 'unknown' : 'succeeded', created_at: now, updated_at: now, snapshot: state.process }; state.jobs[job.request_id] = job;
        if (state.actionReplyLost) { state.actionReplyLost = false; return fail('隔离动作回应丢失，结果待核对', 503, 'unavailable'); }
        return json(job);
      }
      if (method === 'PUT' && p === '/api/v1/alarms/1/acknowledgement') {
        assert.equal(row.headers.if_match, JSON.stringify(String(state.alarm.revision)));
        if (state.alarmConflict) { state.alarmConflict = false; return fail('隔离告警版本冲突'); }
        state.alarm.acknowledged_at = now; state.alarm.acknowledged_by = 'button-fixture'; state.alarm.revision++; return json(state.alarm);
      }
      if (method === 'PUT' && p === '/api/v1/alarms/1/silence') {
        assert.equal(row.headers.if_match, JSON.stringify(String(state.alarm.revision)));
        if (state.silenceFailure) { state.silenceFailure = false; return fail('隔离静默操作不可用', 503, 'unavailable'); }
        state.alarm.silenced_until = row.body.silenced_until; state.alarm.revision++; return json(state.alarm);
      }
      if (method === 'PUT' && p === ops + '/logging') {
        assert.equal(row.body.source_revision, 7); assert.equal(row.headers.if_match, JSON.stringify(state.logging.config_revision));
        if (state.loggingConflict) { state.loggingConflict = false; state.logging.config_revision = 'file-external'; state.logging.configured_level = 'warn'; state.logging.configured_spec = 'warn'; return fail('隔离日志配置版本冲突'); }
        if (state.loggingFailure) { state.loggingFailure = false; return fail('隔离日志等级保存不可用', 503, 'unavailable'); }
        state.logging = { ...state.logging, configured_level: row.body.level, configured_spec: row.body.level, config_revision: 'log-saved-' + count('PUT', p), restart_required: true, status: 'Saved' }; return json(state.logging);
      }
      assert.equal(method, 'GET', `Unexpected fixture write: ${method} ${p}`);
      if (p === '/api/v1/events') return route.fulfill({ contentType: 'text/event-stream', body: 'retry: 60000\n: fixture only\n\n' });
      if (p === '/api/v1/auth/session') return json({ authenticated: true, username: 'button-fixture' });
      if (p === '/api/v1/overview') return json({ manager_state: 'Running', source_count: 1, connected_sources: 1, data_quality: { total: 1, good: 1, bad: 0 } });
      if (p === '/api/v1/sources') return json([{ ...source, connection_state: state.sourceOnline ? 'Connected' : 'Disconnected' }]);
      if (p === '/api/v1/groups') return json([group]);
      if (p === '/api/v1/sessions') return json([]);
      if (p === '/api/v1/fleet') return json({ enabled: false, sources: [] });
      if (p === '/api/v1/alarms') return json({ items: [state.alarm], total: 101, limit: Number(url.searchParams.get('limit') || 50), offset: Number(url.searchParams.get('offset') || 0) });
      if (p === '/api/v1/source-events') return json({ items: [{ id: 1, source_id: identity.source_id, kind: 'connection_state', previous: 'Disconnected', current: 'Connected', occurred_at: now, message: '隔离状态历史事件' }], total: 1, limit: 50, offset: 0 });
      if (p === '/api/v1/management-audit') return json({ items: [{ id: 1, kind: 'source.operation.completed', actor: 'button-fixture', target: identity.source_id, revision: 1, occurred_at: now, details: { operation_id: 'audit-fixture', action: 'set_log_level', log_level: 'debug', outcome: 'success' } }], total: 1, limit: 50, offset: 0 });
      if (p === '/api/v1/calculations/status') return json({ active_revision: 0, rule_count: 0, good_count: 0, bad_count: 0, default_route_revision: 0, last_evaluation_duration_ms: 0, routing_mode: 'DefaultSources' });
      if (p === prefix + '/process/binding') return json(state.binding);
      if (p === prefix + '/process/status') return state.processFailure ? fail('隔离Agent不可达', 503, 'unavailable') : json(state.process);
      if (p === prefix + '/process/log') return json({ ...identity, binding_revision: state.binding.revision, instance_id: state.binding.instance_id, text: 'fixture guardian log\n', size_bytes: 21, truncated: false });
      if (p === prefix + '/process/operations') { const offset = Number(url.searchParams.get('offset') || 0); return json({ ...identity, total: 21, limit: 20, offset, items: Array.from({ length: offset ? 1 : 20 }, (_, i) => ({ ...identity, request_id: 'history-' + (offset + i), binding_revision: 1, instance_id: state.binding.instance_id, action: 'restart', state: 'succeeded', created_at: now, updated_at: now })) }); }
      if (p.startsWith(prefix + '/process/operations/')) return state.jobs[p.split('/').at(-1)] ? json(state.jobs[p.split('/').at(-1)]) : fail('unknown fixture request', 404, 'not_found');
      if (p === ops + '/capabilities') return json({ ...identity, supported: true, schema_version: 1, features: ['acquisition', 'configuration', 'configuration_forms', 'logs', 'station_versions', 'logging_configuration'], max_config_bytes: 2097152, max_log_bytes: 65536, configuration_apply: 'restart' });
      if (p === ops + '/logging') return json(state.logging);
      if (p === ops + '/status') return json(state.acquisition);
      if (p === ops + '/configs') return json({ ...identity, items: [state.config] });
      if (p === ops + '/config') return json(url.searchParams.has('backup_id') ? { ...state.config, content: '# backup\n[settings]\ncommand_interval_ms = 15\n', viewing_backup_id: 'backup-1' } : state.config);
      if (p === ops + '/logs') return json({ ...identity, items: [{ name: 'fixture.log', size_bytes: 100000, generation: state.logGeneration, modified_at: now }] });
      if (p === ops + '/log') {
        if (state.logFailure === '503') return fail('隔离日志不可达', 503, 'unavailable');
        if (state.logFailure === '409' || url.searchParams.get('generation') !== state.logGeneration) return fail('隔离日志代次变化', 409, 'log_generation_conflict');
        const offset = url.searchParams.get('tail') === 'true' ? 100000 - Number(url.searchParams.get('limit')) : Number(url.searchParams.get('offset')); const next = Math.min(100000, offset + Number(url.searchParams.get('limit')));
        return json({ ...identity, name: 'fixture.log', generation: state.logGeneration, offset, next_offset: next, size_bytes: 100000, eof: next >= 100000, truncated: false, text: `fixture log offset=${offset} q=${url.searchParams.get('q') || ''} level=${url.searchParams.get('level') || ''}\n` });
      }
      if (p.endsWith('/topology')) return json({ source_id: identity.source_id, supported: true, revision: 7, schema_version: 1, ports: [{ port_id: port.port_id, port_name: port.port_name, devices: [{ device_id: '11', device_address: 11, name: device.name, point_count: 1 }] }] });
      if (p === '/api/v1/device-versions') {
        const row = { ...device, ...identity, source_name: source.name, station_revision: state.acquisition.station_revision, port_id: port.port_id, port_name: port.port_name, device_id: '11', device_name: device.name, version_supported: true, source_online: true, port_enabled: port.enabled, port_applied_enabled: port.applied_enabled, port_open: port.open, device_read_enabled: device.read_enabled, applied_device_read_enabled: device.applied_read_enabled, control_pending: false, pending_commands: 0 };
        const page = Number(url.searchParams.get('page') || 1), size = Number(url.searchParams.get('page_size') || 50);
        return json({ items: [row], total: 101, page, page_size: size, summary: { total: 101, domestic: 101, legacy_russian: 0, unknown: 0, mismatch: 0, failed: 0, offline_cached: 0, lower_software_versions: [] } });
      }
      return json({ items: [], total: 0, limit: 50, offset: 0 });
    } catch (error) { errors.push('fixture contract: ' + error.message); return json({ error: { message: error.message } }, 500); }
  });
  return { page, context, state };
}
async function drawer(page, tab) { await page.goto(base + '/#/sources?operations=' + identity.source_id); await page.getByRole('tab', { name: tab, exact: true }).click(); }
async function clickRefresh(page, label, p) { const before = count('GET', p); await page.getByRole('button', { name: label, exact: true }).click(); await until(() => count('GET', p) > before, label + ' request'); }
async function configChecks() {
  const { page, context, state } = await openFixture();
  try {
    await drawer(page, '配置'); const raw = page.getByRole('textbox', { name: '配置内容 config.toml', exact: true });
    await page.getByLabel('控制命令最小间隔(ms)', { exact: true }).waitFor();
    await step('配置', '刷新文件列表', '重新读取列表，不保存文件', () => clickRefresh(page, '刷新文件列表', ops + '/configs'), () => assert.equal(count('PUT', ops + '/config'), 0));
    await step('配置', '参数显示范围、查找参数', '范围可选择，搜索跨全部字段', async () => { await page.getByLabel('参数显示范围').selectOption('全部参数'); await page.getByPlaceholder('搜索全部参数，例如：发送保护、日志缓存').fill('不存在'); await page.getByText('没有匹配的参数。数组、点表和其它配置可在下方原文编辑。').waitFor(); await page.getByPlaceholder('搜索全部参数，例如：发送保护、日志缓存').fill(''); }, () => assert.ok(true));
    await step('配置', '撤销参数修改', '只撤销待合并参数，不保存', async () => { await page.getByLabel('控制命令最小间隔(ms)', { exact: true }).fill('500'); await page.getByRole('button', { name: '撤销参数修改', exact: true }).click(); }, async () => assert.equal(await page.getByLabel('控制命令最小间隔(ms)', { exact: true }).inputValue(), '0'));
    await step('配置', '下载完整编辑记录（JSON）', '包含待合并参数及基线，不请求保存', async () => { await page.getByLabel('控制命令最小间隔(ms)', { exact: true }).fill('500'); await page.getByText('导入、下载与备份（可选）', { exact: true }).click(); const record = JSON.parse(await download(page, page.getByRole('button', { name: '下载完整编辑记录（JSON）', exact: true }))); assert.equal(record.draft.parameter_edits['settings.command_interval_ms'], '500'); assert.equal(record.file.revision, 'file-1'); }, () => assert.equal(count('PUT', ops + '/config'), 0));
    await step('配置', '校验当前草稿（参数合并）', '准备带参数编辑并校验，保存才可用', async () => { await page.getByRole('button', { name: '校验当前草稿', exact: true }).click(); await until(() => page.getByRole('button', { name: '保存到下级', exact: true }).isEnabled(), 'save enabled'); }, () => assert.ok(requests.some(r => r.path === ops + '/config/prepare' && r.body?.edits?.[0]?.value === 500)));
    await step('配置', '保存到下级', '带原文件If-Match保存，不重启', async () => { await page.getByRole('button', { name: '保存到下级', exact: true }).click(); await page.getByText('配置已保存到下级文件；需要手动重启下级后生效，本操作未重启程序。').waitFor(); }, () => { assert.match(state.config.content, /500/); assert.equal(count('POST', prefix + '/process/actions'), 0); });
    await step('配置', '前往进程页应用已保存配置、仅管理进程', '只转页并固定配置版本，不直接重启', async () => { await page.getByRole('button', { name: '前往进程页应用已保存配置', exact: true }).click(); await page.getByRole('button', { name: '仅管理进程，不核对该配置', exact: true }).click(); }, () => assert.equal(count('POST', prefix + '/process/actions'), 0));
    await page.getByRole('tab', { name: '配置', exact: true }).click(); await page.getByText('配置原文（高级编辑；点表 CSV 也在此编辑）', { exact: true }).click();
    await step('配置', '无效原文校验', '显示配置错误且禁止保存', async () => { await raw.fill('INVALID'); await page.getByRole('button', { name: '校验当前草稿', exact: true }).click(); await page.getByText('当前草稿校验未通过', { exact: true }).waitFor(); }, async () => assert.ok(await page.getByRole('button', { name: '保存到下级', exact: true }).isDisabled()));
    await step('配置', '仅点表提示校验', '提示不阻止保存', async () => { await raw.fill('# WARN_ONLY\n[settings]\ncommand_interval_ms = 10\n'); await page.getByRole('button', { name: '校验当前草稿', exact: true }).click(); await page.getByText('配置可以保存，以下提示不阻止保存', { exact: true }).waitFor(); }, async () => assert.ok(await page.getByRole('button', { name: '保存到下级', exact: true }).isEnabled()));
    await step('配置', '保存409冲突', '保留草稿，不自动重试写入', async () => { state.configConflict = true; const n = count('PUT', ops + '/config'); await page.getByRole('button', { name: '保存到下级', exact: true }).click(); await page.getByText(/保存冲突：草稿及原版本已保留/).waitFor(); assert.equal(count('PUT', ops + '/config'), n + 1); }, async () => assert.match(await raw.inputValue(), /WARN_ONLY/));
    await page.getByText('导入、下载与备份（可选）', { exact: true }).click();
    await step('配置', '下载草稿、下载已读取配置', '分别下载编辑内容和服务器外部新版本', async () => { assert.match(await download(page, page.getByRole('button', { name: '下载草稿', exact: true })), /WARN_ONLY/); assert.match(await download(page, page.getByRole('button', { name: '下载已读取配置', exact: true })), /external change/); }, () => assert.ok(true));
    await page.getByText('文件版本与放弃更改', { exact: true }).click();
    await step('配置', '刷新文件版本（保留草稿）', '读新版本但保留编辑内容', () => clickRefresh(page, '刷新文件版本（保留草稿）', ops + '/config'), async () => assert.match(await raw.inputValue(), /WARN_ONLY/));
    await step('配置', '放弃草稿、取消放弃', '取消后草稿仍在', async () => { await page.getByRole('button', { name: '放弃草稿并载入最新', exact: true }).click(); await page.getByRole('button', { name: '取消放弃', exact: true }).click(); }, async () => assert.match(await raw.inputValue(), /WARN_ONLY/));
    await step('配置', '确认放弃并载入最新', '成功读取后才替换草稿', async () => { await page.getByRole('button', { name: '放弃草稿并载入最新', exact: true }).click(); await page.getByRole('button', { name: '确认放弃并载入最新', exact: true }).click(); await until(async () => (await raw.inputValue()).includes('external change'), 'latest loaded'); }, () => assert.ok(true));
    await step('配置', '载入备份为草稿', '只载入内容，保持当前文件CAS基线', async () => { await page.getByLabel('自动备份版本').selectOption('backup-1'); await page.getByRole('button', { name: '载入备份为草稿', exact: true }).click(); await until(async () => (await raw.inputValue()).includes('# backup'), 'backup draft'); }, () => assert.equal(count('PUT', ops + '/config'), 2));
    await step('配置', '本地导入、取消载入、确认替换草稿', '脏草稿须确认，导入不会保存', async () => { const input = page.getByLabel('从本地文件载入草稿'); const file = { name: 'input.toml', mimeType: 'text/plain', buffer: Buffer.from('[settings]\ncommand_interval_ms = 90\n') }; await input.setInputFiles(file); await page.getByRole('button', { name: '取消载入', exact: true }).click(); assert.match(await raw.inputValue(), /backup/); await input.setInputFiles(file); await page.getByRole('button', { name: '确认替换草稿', exact: true }).click(); }, async () => assert.match(await raw.inputValue(), /90/));
    await step('配置', '关闭脏草稿：保留、放弃并关闭', '保留不丢失，明确放弃才关闭且不保存', async () => { await page.getByRole('button', { name: '关闭详情', exact: true }).click(); const modal = page.getByRole('dialog', { name: '放弃未保存的配置草稿？' }); await modal.getByRole('button', { name: '保留草稿，继续编辑', exact: true }).click(); assert.match(await raw.inputValue(), /90/); await page.getByRole('button', { name: '关闭详情', exact: true }).click(); await modal.getByRole('button', { name: '放弃草稿并关闭', exact: true }).click(); await page.getByRole('dialog', { name: '下级运维 · button-fixture' }).waitFor({ state: 'hidden' }); }, () => assert.equal(count('PUT', ops + '/config'), 2));
  } finally { await context.close(); }
}
async function acquisitionChecks() {
  const { page, context, state } = await openFixture(); const port = state.acquisition.ports[0], device = port.devices[0];
  try {
    await drawer(page, '采集');
    await step('采集', '刷新实际状态', '只读刷新，不操作串口', () => clickRefresh(page, '刷新实际状态', ops + '/status'), () => assert.equal(count('PUT', ops + '/port'), 0));
    await step('采集', '关闭串口、取消', '确认前不发送请求', async () => { await page.getByRole('button', { name: '关闭串口 隔离串口', exact: true }).click(); const d = page.getByRole('dialog', { name: '确认关闭物理串口', exact: true }); assert.ok(await d.getByRole('button', { name: '确认关闭串口', exact: true }).isDisabled()); await d.getByRole('button', { name: '取消', exact: true }).click(); }, () => assert.equal(count('PUT', ops + '/port'), 0));
    await step('采集', '确认关闭串口、启用串口', '确认后各提交一次并更新已应用状态', async () => { await page.getByRole('button', { name: '关闭串口 隔离串口', exact: true }).click(); const d = page.getByRole('dialog', { name: '确认关闭物理串口', exact: true }); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '确认关闭串口', exact: true }).click(); await page.getByRole('button', { name: '启用串口 隔离串口', exact: true }).click(); await page.getByRole('button', { name: '关闭串口 隔离串口', exact: true }).waitFor(); }, () => assert.ok(port.enabled && port.open));
    await step('采集', '停读、恢复读取', '只修改固定站点，保留端口和来源CAS', async () => { await page.getByRole('button', { name: '停读 /fixture/PORT0 11', exact: true }).click(); await page.getByRole('button', { name: '恢复读取 /fixture/PORT0 11', exact: true }).click(); await page.getByRole('button', { name: '停读 /fixture/PORT0 11', exact: true }).waitFor(); }, () => assert.ok(device.read_enabled));
    await step('采集', '采集控制409', '只提交一次，冲突显示错误，不重试', async () => { state.acquisitionConflict = true; const n = count('PUT', ops + '/device-read'); await page.getByRole('button', { name: '停读 /fixture/PORT0 11', exact: true }).click(); await page.getByText(/隔离采集版本冲突/).waitFor(); assert.equal(count('PUT', ops + '/device-read'), n + 1); }, () => assert.ok(device.read_enabled));
    await step('采集', '查询版本、取消', '必须明确确认，不确认不查询', async () => { await page.getByRole('button', { name: '查询版本', exact: true }).click(); const d = page.getByRole('dialog', { name: '查询通信模块版本', exact: true }); assert.ok(await d.getByRole('button', { name: '确认查询', exact: true }).isDisabled()); await d.getByRole('button', { name: '取消', exact: true }).click(); }, () => assert.equal(count('POST', ops + '/device-version/query'), 0));
    await step('采集', '确认查询：硬件无反馈', '完整失败快照提示超时，不冒充查询成功', async () => { state.queryFailure = true; await page.getByRole('button', { name: '查询版本', exact: true }).click(); const d = page.getByRole('dialog', { name: '查询通信模块版本', exact: true }); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '确认查询', exact: true }).click(); await page.getByText(/隔离硬件等待超时/).first().waitFor(); }, () => assert.equal(device.communication_module_version, 'V1.4'));
    await step('采集', '设置类型、确认保存', '确认目标后保存俄供，随后禁用查询', async () => { await page.getByRole('button', { name: '设置类型', exact: true }).click(); const d = page.getByRole('dialog', { name: '设置通信模块类型', exact: true }); await d.getByRole('combobox').selectOption('legacy_russian'); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '确认保存', exact: true }).click(); await d.waitFor({ state: 'hidden' }); }, async () => assert.ok(await page.getByRole('button', { name: '查询版本', exact: true }).isDisabled()));
  } finally { await context.close(); }
}
async function processChecks() {
  const { page, context, state } = await openFixture();
  try {
    await drawer(page, '进程');
    await step('进程', '刷新进程与作业', '读取状态，不发启停', () => clickRefresh(page, '刷新进程与作业', prefix + '/process/status'), () => assert.equal(count('POST', prefix + '/process/actions'), 0));
    await step('进程', '编辑绑定、放弃编辑', '放弃恢复已读值且无PUT', async () => { await page.getByRole('button', { name: '编辑守护绑定', exact: true }).click(); await page.getByLabel('守护代理 URL', { exact: true }).fill('http://changed.invalid:8090'); await page.getByRole('button', { name: '放弃编辑并载入已读绑定', exact: true }).click(); }, async () => assert.equal(await page.getByLabel('守护代理 URL', { exact: true }).inputValue(), state.binding.agent_url));
    await step('进程', '刷新绑定（保留编辑）', '只刷新绑定，不覆盖未保存文本', async () => { await page.getByLabel('守护代理 URL', { exact: true }).fill('http://changed.invalid:8090'); await clickRefresh(page, '刷新绑定（保留编辑）', prefix + '/process/binding'); }, async () => assert.equal(await page.getByLabel('守护代理 URL', { exact: true }).inputValue(), 'http://changed.invalid:8090'));
    await step('进程', '保存守护绑定：409及成功', '冲突不重试；再次明确提交成功后基线更新', async () => { state.bindingConflict = true; const n = count('PUT', prefix + '/process/binding'); await page.getByRole('button', { name: '保存守护绑定', exact: true }).click(); await page.getByText(/隔离绑定冲突/).first().waitFor(); assert.equal(count('PUT', prefix + '/process/binding'), n + 1); await page.getByRole('button', { name: '保存守护绑定', exact: true }).click(); await until(() => state.binding.revision === 2, 'binding saved'); }, () => assert.equal(state.binding.agent_url, 'http://changed.invalid:8090'));
    // Binding inputs remain visible, but a successful save clears dirty guards.
    for (const action of ['停止', '启动', '重启']) {
      await step('进程', action + '下级：取消', '弹窗不发送动作，明确取消后状态不变', async () => { await page.getByRole('button', { name: action + '下级', exact: true }).click(); const d = page.getByRole('dialog', { name: '确认' + action + '下级进程', exact: true }); assert.ok(await d.getByRole('button', { name: '确认' + action + '进程', exact: true }).isDisabled()); const n = count('POST', prefix + '/process/actions'); await d.getByRole('button', { name: '取消', exact: true }).click(); assert.equal(count('POST', prefix + '/process/actions'), n); }, () => assert.ok(true));
      await step('进程', action + '下级：明确执行', '固定实例、版本及新请求ID只提交一次；读回终态', async () => { const n = count('POST', prefix + '/process/actions'); await page.getByRole('button', { name: action + '下级', exact: true }).click(); const d = page.getByRole('dialog', { name: '确认' + action + '下级进程', exact: true }); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '确认' + action + '进程', exact: true }).click(); await until(() => count('POST', prefix + '/process/actions') === n + 1, action + ' post'); await page.getByText('进程动作已确认完成；OPC 连接、串口采集与配置生效状态仍需分别核对。', { exact: true }).waitFor(); }, () => assert.equal(state.process.state, action === '停止' ? 'stopped' : 'running'));
    }
    await step('进程', '读取、刷新、下载、收起守护日志', '只读固定日志，下载为实际读取文本', async () => { await page.getByRole('button', { name: '读取守护日志', exact: true }).click(); await clickRefresh(page, '刷新守护日志', prefix + '/process/log'); assert.match(await download(page, page.getByRole('button', { name: '下载已读取守护日志', exact: true })), /fixture guardian log/); await page.getByRole('button', { name: '收起守护日志', exact: true }).click(); }, async () => assert.equal(await page.getByLabel('守护日志内容').count(), 0));
    await step('进程', '刷新历史、下一页、上一页', '按offset=20/0读取历史，不影响运行作业', async () => { await clickRefresh(page, '刷新操作历史', prefix + '/process/operations'); await page.getByRole('button', { name: '下一页操作', exact: true }).click(); await until(() => requests.some(r => r.path === prefix + '/process/operations' && r.query.offset === '20'), 'history next'); await page.getByRole('button', { name: '上一页操作', exact: true }).click(); }, () => assert.ok(true));
    await step('进程', '动作回复503后刷新原请求', '保留未知结果和原ID，禁止重投，补查终态后解锁', async () => {
      state.actionReplyLost = true; const n = count('POST', prefix + '/process/actions');
      await page.getByRole('button', { name: '重启下级', exact: true }).click(); const d = page.getByRole('dialog', { name: '确认重启下级进程', exact: true }); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '确认重启进程', exact: true }).click();
      await page.getByText(/进程作业待完成或结果未知/).waitFor(); assert.ok(await page.getByRole('button', { name: '重启下级', exact: true }).isDisabled());
      await clickRefresh(page, '刷新进程与作业', prefix + '/process/status'); assert.equal(count('POST', prefix + '/process/actions'), n + 1);
      const id = requests.filter(r => r.method === 'POST' && r.path === prefix + '/process/actions').at(-1).body.request_id;
      state.jobs[id] = { ...state.jobs[id], state: 'succeeded' };
      await clickRefresh(page, '刷新进程与作业', prefix + '/process/status'); await until(() => page.getByRole('button', { name: '重启下级', exact: true }).isEnabled(), 'original job reconciled');
      assert.equal(count('POST', prefix + '/process/actions'), n + 1);
    }, () => assert.ok(true));
    await step('进程', '状态503、刷新恢复', '旧快照不能启停，恢复读后重新允许', async () => { state.processFailure = true; await clickRefresh(page, '刷新进程与作业', prefix + '/process/status'); await page.getByText('代理状态未确认，不能判断进程已停止', { exact: true }).waitFor(); assert.ok(await page.getByRole('button', { name: '重启下级', exact: true }).isDisabled()); state.processFailure = false; await clickRefresh(page, '刷新进程与作业', prefix + '/process/status'); }, async () => until(() => page.getByRole('button', { name: '重启下级', exact: true }).isEnabled(), 'recovered safe restart'));
  } finally { await context.close(); }
}
async function logChecks() {
  const { page, context, state } = await openFixture();
  try {
    await drawer(page, '日志');
    await step('日志', '刷新日志文件列表', '重新读取文件清单', () => clickRefresh(page, '刷新日志文件列表', ops + '/logs'), () => assert.ok(true));
    await page.getByLabel('日志内容', { exact: true }).waitFor();
    await step('日志', '应用日志筛选', '关键字与等级进入有界日志请求', async () => { await page.getByLabel('日志关键字').fill('needle'); await page.getByLabel('日志等级', { exact: true }).selectOption('WARN'); await page.getByRole('button', { name: '应用日志筛选', exact: true }).click(); await page.getByLabel('日志内容', { exact: true }).getByText(/q=needle level=WARN/).waitFor(); }, () => assert.ok(requests.some(r => r.path === ops + '/log' && r.query.q === 'needle' && r.query.level === 'WARN')));
    await step('日志', '每页上限、刷新当前页', '采用所选字节上限后只读取当前页', async () => { await page.getByLabel('日志每页大小').selectOption('4096'); await clickRefresh(page, '刷新当前页', ops + '/log'); }, () => assert.equal(requests.filter(r => r.path === ops + '/log').at(-1).query.limit, '4096'));
    await step('日志', '下载当前页', '下载当前已读文本，不拉全文件', async () => { assert.match(await download(page, page.getByRole('button', { name: '下载当前页', exact: true })), /q=needle level=WARN/); }, () => assert.ok(true));
    await step('日志', '从开头、下一页、上一页', '按字节offset翻页', async () => { await page.getByRole('button', { name: '从文件开头读取', exact: true }).click(); await page.getByLabel('日志内容').getByText(/offset=0 /).waitFor(); await page.getByRole('button', { name: '下一页', exact: true }).click(); await page.getByLabel('日志内容').getByText(/offset=4096 /).waitFor(); await page.getByRole('button', { name: '上一页', exact: true }).click(); await page.getByLabel('日志内容').getByText(/offset=0 /).waitFor(); }, () => assert.ok(true));
    await step('日志', '重新从尾部读取、尾部轮询开关', '先取得当前代次；选中跟随，5秒后只读轮询，再关闭', async () => { await page.getByRole('button', { name: '重新从尾部读取', exact: true }).click(); await page.getByLabel('日志内容').getByText(/offset=95904 /).waitFor(); const follow = page.getByRole('checkbox', { name: /尾部轮询/ }); await follow.click(); await until(() => follow.isChecked(), 'follow enabled after tail read'); const n = count('GET', ops + '/log'); await until(() => count('GET', ops + '/log') > n, '5 second follow read'); await follow.click(); await until(async () => !await follow.isChecked(), 'follow off'); }, () => assert.ok(true));
    await step('日志', '409代次冲突与重新从尾部读取', '停止翻页/轮询，不拼接旧页；人工重读新代次', async () => { state.logFailure = '409'; await clickRefresh(page, '刷新当前页', ops + '/log'); await page.getByText('日志已轮转或代次冲突。', { exact: true }).waitFor(); assert.ok(await page.getByRole('button', { name: '下一页', exact: true }).isDisabled()); state.logFailure = ''; state.logGeneration = 'log-2'; await page.getByRole('button', { name: '重新从尾部读取', exact: true }).click(); await until(() => requests.filter(r => r.path === ops + '/log').at(-1).query.generation === 'log-2', 'new log generation'); }, () => assert.ok(true));
    await step('日志', '503与重试', '错误停止轮询；显式重试成功后显示页', async () => { state.logFailure = '503'; await clickRefresh(page, '刷新当前页', ops + '/log'); await page.getByText('读取日志失败，轮询已停止', { exact: true }).waitFor(); state.logFailure = ''; await page.getByRole('button', { name: '重试', exact: true }).click(); await page.getByLabel('日志内容').waitFor(); }, () => assert.ok(true));
  } finally { await context.close(); }
}
async function versionChecks() {
  const { page, context, state } = await openFixture();
  try {
    await page.goto(base + '/#/device-versions'); await page.getByRole('button', { name: '设置类型', exact: true }).waitFor();
    await step('设备版本', '搜索、来源/串口/类型/状态筛选', '筛选进入URL与服务端请求', async () => { await page.getByPlaceholder('搜索来源、串口、站点或版本').fill('V1.4'); await page.getByRole('button', { name: '搜索', exact: true }).click(); await page.locator('label:has(> span:text-is("下级来源")) select').selectOption(identity.source_id); await page.locator('label:has(> span:text-is("串口")) select').selectOption('/fixture/PORT0'); await page.locator('label:has(> span:text-is("配置类型")) select').selectOption('domestic'); await page.locator('label:has(> span:text-is("状态")) select').selectOption('success'); await until(() => requests.some(r => r.path === '/api/v1/device-versions' && r.query.q === 'V1.4' && r.query.source_id === identity.source_id && r.query.status === 'success'), 'version filters'); }, () => assert.ok(true));
    await step('设备版本', '刷新、导出当前页CSV', '刷新当前筛选，并只导出该页', async () => { await clickRefresh(page, '刷新', '/api/v1/device-versions'); assert.match(await download(page, page.getByRole('button', { name: '导出当前页 CSV', exact: true })), /V1.4/); }, () => assert.ok(true));
    await step('设备版本', '下一页、上一页、页码跳转、每页条数', '显示总页数，改变服务端分页参数', async () => { await page.getByRole('button', { name: '下一页', exact: true }).click(); await until(() => page.url().includes('page=2'), 'versions next'); await page.getByRole('button', { name: '上一页', exact: true }).click(); await page.getByLabel('跳转页码').fill('3'); await page.getByRole('button', { name: '跳转', exact: true }).click(); await until(() => page.url().includes('page=3'), 'versions jump'); await page.getByLabel('每页条数').selectOption('100'); }, () => assert.ok(true));
    await step('设备版本', '全选当前页、清除选择', '仅更改浏览器选择，不写下级', async () => { await page.getByLabel('选择当前页全部站点').check(); await until(() => page.getByRole('button', { name: '批量设置类型', exact: true }).isEnabled(), 'batch enabled'); await page.getByRole('button', { name: '清除选择', exact: true }).click(); }, async () => assert.ok(await page.getByRole('button', { name: '批量设置类型', exact: true }).isDisabled()));
    await step('设备版本', '设置类型、取消', '取消不保存；国产保存需额外确认', async () => { await page.getByRole('button', { name: '设置类型', exact: true }).click(); const d = page.getByRole('dialog', { name: '设置站点模块类型', exact: true }); assert.ok(await d.getByRole('button', { name: '确认保存', exact: true }).isDisabled()); await d.getByRole('button', { name: '取消', exact: true }).click(); }, () => assert.equal(count('PUT', ops + '/device-module-type'), 1));
    await step('设备版本', '设置类型409', '每行显示冲突，不重试或改写目标', async () => { state.versionConflict = true; const n = count('PUT', ops + '/device-module-type'); await page.getByRole('button', { name: '设置类型', exact: true }).click(); const d = page.getByRole('dialog', { name: '设置站点模块类型', exact: true }); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '确认保存', exact: true }).click(); await page.getByText(/操作冲突，请刷新并重新核对目标/).waitFor(); assert.equal(count('PUT', ops + '/device-module-type'), n + 1); }, () => assert.ok(true));
    await step('设备版本', '查询版本、取消与明确开始查询', '取消不查询，确认后显示失败快照并保留旧版本', async () => { await page.getByRole('button', { name: '查询版本', exact: true }).click(); let d = page.getByRole('dialog', { name: '查询设备版本', exact: true }); assert.ok(await d.getByRole('button', { name: '开始查询', exact: true }).isDisabled()); await d.getByRole('button', { name: '取消', exact: true }).click(); state.queryFailure = true; await page.getByRole('button', { name: '查询版本', exact: true }).click(); d = page.getByRole('dialog', { name: '查询设备版本', exact: true }); await d.getByRole('checkbox').check(); await d.getByRole('button', { name: '开始查询', exact: true }).click(); await page.getByText(/查询未成功：隔离硬件等待超时/).waitFor(); }, () => assert.equal(state.acquisition.ports[0].devices[0].communication_module_version, 'V1.4'));
    await step('设备版本', '批量设置类型、确认俄供', '批量目标明确、更新后查询按钮禁用', async () => { await page.getByLabel('选择当前页全部站点').check(); await page.getByRole('button', { name: '批量设置类型', exact: true }).click(); const d = page.getByRole('dialog', { name: '设置站点模块类型', exact: true }); await d.getByRole('combobox').selectOption('legacy_russian'); await d.getByRole('button', { name: '确认保存', exact: true }).click(); await page.getByText('模块类型已保存', { exact: true }).waitFor(); }, async () => assert.ok(await page.getByRole('button', { name: '查询版本', exact: true }).isDisabled()));
  } finally { await context.close(); }
}
async function alarmChecks() {
  const { page, context, state } = await openFixture();
  try {
    await page.goto(base + '/#/operations'); await page.getByRole('button', { name: '确认', exact: true }).waitFor();
    await step('告警与审计', '告警确认409', '携带revision，冲突保留未确认且不重试', async () => { state.alarmConflict = true; const n = count('PUT', '/api/v1/alarms/1/acknowledgement'); await page.getByRole('button', { name: '确认', exact: true }).click(); await page.getByText('隔离告警版本冲突', { exact: true }).waitFor(); assert.equal(count('PUT', '/api/v1/alarms/1/acknowledgement'), n + 1); }, async () => assert.ok(await page.getByRole('button', { name: '确认', exact: true }).isEnabled()));
    await step('告警与审计', '告警确认成功', '明确再次提交后显示已确认并禁用重复确认', async () => { await page.getByRole('button', { name: '确认', exact: true }).click(); await page.getByText('已确认', { exact: true }).waitFor(); }, async () => assert.ok(await page.getByRole('button', { name: '确认', exact: true }).isDisabled()));
    await step('告警与审计', '静默503', '失败不显示静默成功，不自动重试', async () => { state.silenceFailure = true; const n = count('PUT', '/api/v1/alarms/1/silence'); await page.getByRole('button', { name: '静默 1 小时', exact: true }).click(); await page.getByText('隔离静默操作不可用', { exact: true }).waitFor(); assert.equal(count('PUT', '/api/v1/alarms/1/silence'), n + 1); }, async () => assert.ok(await page.getByRole('button', { name: '静默 1 小时', exact: true }).isEnabled()));
    await step('告警与审计', '静默1小时、取消静默', '使用最新revision和期限；取消发送空期限', async () => { await page.getByRole('button', { name: '静默 1 小时', exact: true }).click(); await page.getByRole('button', { name: '取消静默', exact: true }).click(); await page.getByRole('button', { name: '静默 1 小时', exact: true }).waitFor(); }, () => { assert.equal(state.alarm.silenced_until, ''); const writes = requests.filter(r => r.method === 'PUT' && r.path === '/api/v1/alarms/1/silence'); assert.equal(writes.at(-1).body.silenced_until, ''); assert.equal(writes.at(-1).headers.if_match, '"3"'); });
    await step('告警与审计', '搜索、来源/状态/时间筛选、刷新', '全部状态不传status，搜索与来源进入请求，刷新不写', async () => { await page.getByPlaceholder('搜索来源、类型、目标或信息').fill('隔离'); await page.getByRole('button', { name: '搜索', exact: true }).click(); await page.locator('label:has(> span:text-is("来源")) select').selectOption(identity.source_id); await page.getByLabel('告警状态', { exact: true }).selectOption('all'); await page.getByLabel('时间范围', { exact: true }).selectOption('all'); await clickRefresh(page, '刷新', '/api/v1/alarms'); }, () => { const request = requests.filter(r => r.path === '/api/v1/alarms').at(-1); assert.equal(request.query.status, undefined); assert.equal(request.query.q, '隔离'); assert.equal(request.query.source_id, identity.source_id); });
    await step('告警与审计', '下一页、上一页、跳转、每页条数', '按offset分页，显示总页数，修改每页重置页码', async () => { await page.getByRole('button', { name: '下一页', exact: true }).click(); await until(() => page.url().includes('page=2'), 'alarm next'); await page.getByRole('button', { name: '上一页', exact: true }).click(); await page.getByLabel('跳转页码').fill('3'); await page.getByRole('button', { name: '跳转', exact: true }).click(); await until(() => page.url().includes('page=3'), 'alarm jump'); await page.getByLabel('每页条数').selectOption('100'); }, () => assert.ok(true));
    await step('告警与审计', '状态历史标签、刷新', '读取来源历史，不确认或静默告警', async () => { await page.getByRole('tab', { name: '状态历史', exact: true }).click(); await page.getByText('隔离状态历史事件', { exact: true }).waitFor(); await clickRefresh(page, '刷新', '/api/v1/source-events'); }, () => assert.ok(true));
    await step('告警与审计', '管理审计标签、查看JSON/收起、刷新', '仅展开技术明细及读取审计', async () => { await page.getByRole('tab', { name: '管理审计', exact: true }).click(); await page.getByText('查看 JSON', { exact: true }).click(); await page.locator('pre').getByText(/audit-fixture/).waitFor(); await page.getByText('查看 JSON', { exact: true }).click(); await clickRefresh(page, '刷新', '/api/v1/management-audit'); }, () => assert.ok(true));
  } finally { await context.close(); }
}
async function loggingLevelChecks() {
  const { page, context, state } = await openFixture();
  try {
    await page.goto(base + '/#/lower-logs?source=' + identity.source_id);
    await page.getByText('调整下级日志等级（与查看筛选无关）', { exact: true }).click();
    await page.getByLabel('保存的日志等级', { exact: true }).waitFor();
    await step('下级日志等级', '保存等级409、放弃选择并重新核对', '保留原CAS不重试；明确放弃后采用已读新配置', async () => {
      await page.getByLabel('保存的日志等级', { exact: true }).selectOption('debug'); state.loggingConflict = true;
      const n = count('PUT', ops + '/logging'); await page.getByRole('button', { name: '保存等级', exact: true }).click();
      await page.getByText('隔离日志配置版本冲突', { exact: true }).waitFor(); assert.equal(count('PUT', ops + '/logging'), n + 1);
      assert.equal(await page.getByLabel('保存的日志等级', { exact: true }).inputValue(), 'debug');
      await page.getByRole('button', { name: '放弃选择并按当前配置重新核对', exact: true }).click();
      await until(async () => await page.getByLabel('保存的日志等级', { exact: true }).inputValue() === 'warn', 'latest configured log level');
    }, async () => assert.ok(await page.getByRole('button', { name: '保存等级', exact: true }).isDisabled()));
    await step('下级日志等级', '保存等级503', '失败保留选择，不伪造成功或自动重试', async () => {
      await page.getByLabel('保存的日志等级', { exact: true }).selectOption('trace'); state.loggingFailure = true;
      const n = count('PUT', ops + '/logging'); await page.getByRole('button', { name: '保存等级', exact: true }).click();
      await page.getByText('隔离日志等级保存不可用', { exact: true }).waitFor(); assert.equal(count('PUT', ops + '/logging'), n + 1);
    }, () => assert.equal(state.logging.configured_level, 'warn'));
    await step('下级日志等级', '保存等级成功', '只保存配置，运行等级保持INFO，明确提示需重启', async () => {
      const n = count('POST', prefix + '/process/actions'); await page.getByRole('button', { name: '保存等级', exact: true }).click();
      await page.getByText('日志等级已保存；重启该下级后生效。', { exact: true }).waitFor(); assert.equal(count('POST', prefix + '/process/actions'), n);
      await page.getByText('配置尚未应用。', { exact: true }).waitFor();
    }, () => { assert.equal(state.logging.configured_level, 'trace'); assert.equal(state.logging.active_level, 'info'); return '已保存TRACE、运行仍为INFO；无进程动作请求'; });
  } finally { await context.close(); }
}
(async () => {
  fs.mkdirSync(output, { mode: 0o700 });
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve)); base = 'http://127.0.0.1:' + server.address().port;
  browser = await chromium.launch({ headless: true });
  try {
    if (areas.has('configuration')) await configChecks();
    if (areas.has('acquisition')) await acquisitionChecks();
    if (areas.has('process')) await processChecks();
    if (areas.has('logs')) await logChecks();
    if (areas.has('versions')) await versionChecks();
    if (areas.has('alarms')) await alarmChecks();
    if (areas.has('logging-level')) await loggingLevelChecks();
    assert.deepEqual(errors, []); assert.deepEqual(blocked, []);
    const result = { passed: true, fixtures: true, areas: [...areas], real_backend_acceptance: false, real_hardware_acceptance: false, checks, clicks, requests, errors, blocked };
    fs.writeFileSync(path.join(output, 'result.json'), JSON.stringify(result, null, 2));
    console.log(JSON.stringify({ passed: true, cases: checks.length }));
  } catch (error) {
    await activePage?.screenshot({ path: path.join(output, 'failure.png'), fullPage: true }).catch(() => {});
    fs.writeFileSync(path.join(output, 'failure.json'), JSON.stringify({ error: error.stack, checks, clicks, requests, errors, blocked }, null, 2));
    throw error;
  } finally { await browser?.close(); server.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
