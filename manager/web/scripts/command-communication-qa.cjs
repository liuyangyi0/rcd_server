// Remote-only UI regression. The browser receives bundled files and fixtures
// directly from Playwright. No service is started, no request reaches a device.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');

const dist = path.resolve(__dirname, '../dist');
const output = process.argv[2];
const origin = 'http://127.0.0.1:19081';
const source = { id: 'wire-a', name: '机组通信', revision: 7, enabled: true, connection_state: 'Connected' };
const at = '2026-12-12T01:00:00Z';
const scope = { source_id: source.id, source_revision: source.revision, captured_at: at, generation: 'isolated-1' };
const port = {
  port_id: 'sync', device: '/dev/fixture', enabled: true, baud_rate: 28800, data_bits: 8,
  parity: 'space', stop_bits: 1, tasks: [{ id: 'rx', enabled: true, protocol: 'unit1-to9-v1' }],
  receive_state: 'Open', last_error: '', reconnects: 0, rejected_frames: 0, discarded_bytes: 0, partial_timeouts: 0,
  traffic: { received_bytes: 2200, completed_transmit_bytes: 1650, decoded_frames: 24, decode_errors: 0,
    last_byte_at: at, last_decoded_at: at, last_transmit_at: at },
  transmit: {
    input_mode: 'atomic', single_write_allowed: false, transmit_enabled: true, transmit_state: 'complete',
    send_ready: true, send_wait_reason: '', change_pending: true, required_inputs: 39, received_inputs: 39,
    missing_inputs: 0, stale_inputs: 0, filled_inputs: 0, complete_writes: 18, last_complete_filled_inputs: 38,
    revision: 17, last_complete_revision: 16, last_send_error: '', tx_result_unknown: false, send_on_change: true,
    missing_input_policy: 'fill_normal', input_expiry_enabled: false,
  },
};
const command = { id: 'test-a', port: 'ttyA', source_id: 'serial-a', created_at: at, group_id: 'serial-acquisition',
  node_id: 'ttyA_Send', session_id: 'synthetic-session', request: 'fixture', state: 'TimedOut', duration_ms: 5000,
  tracking: { protocol: 'tracked', phase: 'AckReceived', sent_count: 1, attempt_count: 1 } };
const rows = [command, { ...command, id: 'test-b', state: 'Received', duration_ms: 43 },
  { ...command, id: 'test-c', state: 'Failed', tracking: undefined, error: 'ack_timeout', duration_ms: 150 }];
const pageOf = items => ({ items, page: 1, page_size: 50, total: items.length, offset: 0, limit: 50 });
function response(url) {
  switch (url.pathname.replace(/^\/api\/v1/, '')) {
    case '/healthz': return { checks: { command_audit: 'ok' } };
    case '/auth/session': return { authenticated: true, username: 'tester' };
    case '/sources': return [source];
    case '/groups': case '/sessions': return [];
    case '/sources/wire-a/operations/logging':
      return { ...scope, active_level: 'info', active_spec: 'info', configured_level: 'debug', configured_spec: 'debug',
        config_revision: 'cfg-2', restart_required: true, environment_override: false, http_push_enabled: true, http_push_source_id: source.id };
    case '/sources/wire-a/process/binding':
      return { ...scope, agent_url: '', instance_id: '', revision: 0 };
    case '/sources/wire-a/process/operations':
      return { ...scope, ...pageOf([]) };
    case '/sources/wire-a/operations/capabilities':
      return { ...scope, supported: true, schema_version: 1, features: ['communication_profiles', 'communication_diagnostics', 'logging_configuration'] };
    case '/sources/wire-a/communication/status':
      return { ...scope, instance_id: 'isolated', software_version: 'qa', schema_version: 1, ports: [port] };
    case '/sources/wire-a/communication/points':
      return { ...scope, ...pageOf([{ direction: url.searchParams.get('direction'), name: 'DATA.Buildings.91UBH.Fire',
        node_id: 'ns=2;s=DATA.Buildings.91UBH.Fire', data_type: 'UInt32', description: '楼宇状态',
        writable: false, quality: 'Good', source_timestamp: at, value: 2, error: '' }]) };
    case '/commands':
      return pageOf(rows.filter(row => !url.searchParams.has('status') || row.state === url.searchParams.get('status')));
    case '/commands/test-a':
      return { command, trace: { protocol: 'tracked', snapshot: { phase: 'AckReceived', ack_id: '123',
        attempt_count: 1, sent_count: 1, started_at: at, updated_at: '2026-12-12T01:00:05.020Z',
        attempts: [{ attempt: 1, sent: true, result: 'AckReceived', at: '2026-12-12T01:00:05.018Z' }] } } };
    default: return pageOf([]);
  }
}

(async () => {
  assert.equal(process.env.RCD_QA_REMOTE, '1');
  assert.ok(path.isAbsolute(output));
  fs.mkdirSync(output, { recursive: false });
  const browser = await chromium.launch();
  const errors = [];
  try {
    for (const [width, height] of [[1366, 768], [1920, 1080], [390, 844]]) {
      const page = await browser.newPage({ viewport: { width, height }, locale: 'zh-CN', serviceWorkers: 'block' });
      page.setDefaultTimeout(6500);
      page.on('pageerror', error => errors.push(error.message));
      await page.route('**/*', route => {
        const url = new URL(route.request().url());
        if (url.origin !== origin || route.request().method() !== 'GET') {
          errors.push('Unexpected request ' + url.pathname);
          return route.abort();
        }
        if (route.request().resourceType() === 'eventsource') return route.fulfill({ status: 204 });
        if (url.pathname.startsWith('/api/') || url.pathname === '/healthz') return route.fulfill({ json: response(url) });
        const asset = path.join(dist, url.pathname === '/' ? '/index.html' : url.pathname);
        return asset.startsWith(dist + path.sep) && fs.existsSync(asset) ? route.fulfill({ path: asset }) : route.fulfill({ status: 404 });
      });
      const capture = async name => {
        await page.screenshot({ path: path.join(output, name + '-' + width + '.png'), animations: 'disabled' });
        assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth + 1), name + ' overflow ' + width);
      };
      try {
        await page.goto(origin + '/#/communication?source=wire-a');
        await page.getByText('上次完整写出时补齐').waitFor();
        const previous = page.getByRole('region', { name: '上一包' });
        const next = page.getByRole('region', { name: '下一包' });
        assert.match(await previous.innerText(), /38 项/);
        assert.match(await previous.innerText(), /版本\s*16/);
        assert.match(await next.innerText(), /版本\s*17/);
        assert.match(await next.innerText(), /0 项/);
        assert.doesNotMatch(await next.innerText(), /38 项/);
        await page.getByRole('region', { name: '输入来源' }).waitFor();
        await capture('overview');
        await page.getByRole('tab', { name: '发送输入' }).click();
        const tx = page.getByRole('row').filter({ hasText: 'DATA_Buildings_91UBH_Fire' });
        await tx.waitFor();
        assert.equal(await page.locator('.communication-summary').count(), 0);
        assert.ok(await tx.evaluate(row => row.getBoundingClientRect().top < innerHeight - 32), 'first TX point below viewport');
        assert.match(await tx.innerText(), /仅允许整包提交/);
        assert.match(await tx.innerText(), /客户端输入/);
        await capture('tx');
        await page.getByRole('tab', { name: '接收点位' }).click();
        await page.getByText('只读接收', { exact: true }).first().waitFor();
        await page.goto(origin + '/#/commands');
        const table = page.locator('.command-audit-table');
        await table.waitFor();
        assert.equal(await table.locator('th').count(), 6);
        await capture('commands');
        await table.getByRole('button', { name: '执行过程' }).first().click();
        await page.getByText(/随后确认下级收到 ACK/).waitFor();
        const timeline = page.getByRole('region', { name: '执行时间线' });
        assert.match(await timeline.innerText(), /第 1 次 · 完整写出/);
        assert.match(await timeline.innerText(), /本次发送开始/);
        assert.equal(await timeline.locator('time').count(), 4);
        assert.ok(await page.locator('.detail-drawer.is-open .drawer-body').evaluate(el => el.scrollWidth <= el.clientWidth + 1));
        await capture('trace');
        await page.keyboard.press('Escape');
        await page.getByRole('combobox', { name: '结果', exact: true }).selectOption('TimedOut');
        await page.waitForFunction(() => document.querySelectorAll('.command-audit-table tbody tr').length === 1);
        assert.match(await table.innerText(), /随后确认收到 ACK/);
        await page.goto(origin + '/#/lower-logs?source=wire-a');
        await page.getByText('调整下级日志等级（与查看筛选无关）').click();
        await page.getByRole('link', { name: '打开 wire-a 的进程页' }).click();
        await page.getByRole('tab', { name: '进程', selected: true }).waitFor();
        await page.getByText('尚未绑定进程守护代理').waitFor();
        assert.match(page.url(), /operations=wire-a&tab=process&source_revision=7&config_revision=cfg-2/);
        await capture('process');
        await page.keyboard.press('Escape');
        await page.goto(origin + '/#/sources?operations=wire-a&tab=process&source_revision=6&config_revision=cfg-2');
        await page.getByText(/运维链接已失效/).waitFor();
        assert.equal(await page.getByRole('tab', { name: '进程' }).count(), 0);
        console.log('PASS', width, 'TX, RX, trace, filter, pinned logging shortcut and overflow');
      } catch (e) {
        console.error((await page.locator('body').innerText()).slice(0, 820));
        await page.screenshot({ path: path.join(output, 'failure.png') });
        throw e;
      } finally {
        await page.close();
      }
    }
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
