// Remote 46 only. Explicitly authorized restart of the disabled-serial
// communication child; all manager pages are otherwise read-only.
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const delay = ms => new Promise(r => setTimeout(r, ms));
async function until(fn, label) {
  for (let i = 0; i < 180; i++) { const value = await fn(); if (value) return value; await delay(500); }
  throw new Error(label);
}
(async () => {
  const [output, confirmation] = process.argv.slice(2);
  assert.equal(process.platform, 'linux');
  assert.equal(confirmation, '--confirm-paused');
  assert.ok(path.isAbsolute(output) && !fs.existsSync(output));
  fs.mkdirSync(output, { mode: 0o700 });
  let raw = ''; for await (const chunk of process.stdin) raw += chunk;
  const credentials = JSON.parse(raw); raw = '';
  const browser = await chromium.launch({ headless: true });
  const reports = [], errors = [];
  try {
    for (const host of ['30', '58', '46']) {
      const base = `http://192.168.10.${host}:8087`;
      const context = await browser.newContext({ viewport: { width: 1366, height: 768 }, locale: 'zh-CN' });
      const page = await context.newPage(); page.setDefaultTimeout(30000);
      page.on('pageerror', e => errors.push({ host, message: e.message }));
      async function api(method, route, data, revision) {
        const response = await context.request.fetch(base + route, { method, data,
          headers: { Origin: base, ...(revision === undefined ? {} : { 'If-Match': JSON.stringify(revision) }) } });
        assert.ok(response.ok(), `${host} ${route} ${response.status()}`); return response.json();
      }
      await api('POST', '/api/v1/auth/login', { username: 'admin', password: credentials.manager });
      const report = { host, health: await api('GET', '/healthz'), ready: await api('GET', '/readyz') };
      assert.equal(report.health.ok, true);
      await page.goto(base + '/index.html#/help');
      await page.getByRole('searchbox').first().fill('下拉切换角色');
      await page.getByText('下拉切换角色、自动匹配点表', { exact: true }).first().click();
      await page.getByText(/2号侧对应文档/).waitFor();
      await page.screenshot({ path: path.join(output, `help-${host}.png`) });
      report.help = true;
      if (host === '46') {
        const source = '/api/v1/sources/communicate-46';
        const before = await api('GET', source + '/process/status');
        assert.equal(before.state, 'running');
        assert.equal(before.instance_id, 'communicate-agent-46');
        assert.equal(before.lifecycle_supported, true);
        assert.equal(before.configuration_guard_supported, true);
        const doc = await api('GET', source + '/operations/config?name=config.toml');
        assert.ok(!/enabled\s*=\s*true/.test(doc.content), 'Serial/receive/transmit must remain disabled');
        const form = await api('POST', source + '/operations/config/prepare', {
          source_revision: doc.source_revision, name: 'config.toml', content: doc.content, edits: [] });
        const opc = form.fields.filter(f => f.key.startsWith('opc.'));
        assert.ok(opc.length >= 6 && opc.every(f => f.readonly));
        await page.goto(base + '/index.html#/sources?operations=communicate-46');
        await page.getByRole('tab', { name: '配置', exact: true }).click();
        const role = page.getByLabel('本方通信角色', { exact: true });
        await role.waitFor(); assert.equal(await role.inputValue(), 'unit1');
        assert.equal(await role.getByRole('option', { name: /2号侧.*暂不可选/ }).evaluate(o => o.disabled), true);
        await page.screenshot({ path: path.join(output, 'role-and-serial-46.png') });
        await page.getByRole('tab', { name: '进程', exact: true }).click();
        await page.getByRole('button', { name: '重启下级', exact: true }).click();
        await page.getByRole('checkbox', { name: /我确认此操作/ }).check();
        await page.getByRole('button', { name: '确认重启进程', exact: true }).click();
        const after = await until(async () => {
          const status = await api('GET', source + '/process/status');
          return status.state === 'running' && status.pid !== before.pid && status.lifecycle?.state === 'succeeded' && status;
        }, 'Real communication restart did not complete; inspect original operation, do not replay');
        await until(async () => (await api('GET', source)).connection_state === 'Connected', 'Communication rediscovery');
        const saved = await api('GET', source + '/operations/config?name=config.toml');
        assert.equal(saved.content, doc.content);
        assert.ok(!/enabled\s*=\s*true/.test(saved.content));
        await page.screenshot({ path: path.join(output, 'safe-restart-complete-46.png') });
        report.communication = { before_pid: before.pid, after_pid: after.pid, lifecycle: after.lifecycle,
          serial_enabled: false, fixed_opc_fields_readonly: opc.map(f => f.key) };
      }
      reports.push(report); await context.close();
    }
    assert.deepEqual(errors, []);
    fs.writeFileSync(path.join(output, 'result.json'), JSON.stringify({ passed: true, reports, errors }, null, 2));
    console.log(JSON.stringify({ passed: true, hosts: reports.map(r => r.host), communication_restart: reports[2].communication }));
  } finally { await browser.close(); }
})().catch(e => { console.error(e); process.exitCode = 1; });
