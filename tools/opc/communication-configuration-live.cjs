// Run only on remote 46. Starts disposable loopback services; never calls systemd
// or an installed service, and never enables serial I/O.
const fs = require('node:fs');
const path = require('node:path');
const net = require('node:net');
const { spawn } = require('node:child_process');
const assert = require('node:assert/strict');
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');
const [managerBinary, communicationBinary, outputParent] = process.argv.slice(2).map(v => path.resolve(v));
const source = path.resolve(__dirname, '../..');
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const serialEnabled = content => /^[ \t]*(?:enabled|transmit_enabled)[ \t]*=[ \t]*true[ \t]*(?:#.*)?\r?$/m.test(content);
async function freePort() {
  const server = net.createServer();
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
  const port = server.address().port;
  await new Promise(resolve => server.close(resolve)); return port;
}
async function until(fn, title, timeout = 90000) {
  const end = Date.now() + timeout; let last;
  while (Date.now() < end) { try { const value = await fn(); if (value) return value; } catch (e) { last = e; } await sleep(300); }
  throw new Error(`${title}: ${last || 'timeout'}`);
}
(async () => {
  assert.equal(process.platform, 'linux');
  assert.ok(fs.statSync(managerBinary).isFile() && fs.statSync(communicationBinary).isFile());
  const root = fs.mkdtempSync(path.join(outputParent, 'communication-web-'));
  for (const name of ['state', 'pki', 'logs', 'host/.rcd-host-control']) fs.mkdirSync(path.join(root, name), { recursive: true });
  const [http, opc, lower, agent] = await Promise.all(Array.from({ length: 4 }, freePort));
  const base = `http://127.0.0.1:${http}`, endpoint = `opc.tcp://127.0.0.1:${lower}`;
  const configFile = path.join(root, 'config.toml');
  const template = fs.readFileSync(path.join(source, 'communicate/examples/unit1-receiver.toml'), 'utf8');
  assert.ok(!serialEnabled(template), 'isolated port, task and transmit switches must all be disabled');
  fs.writeFileSync(configFile, template.replace('port = 14842', `port = ${lower}`));
  fs.copyFileSync(path.join(source, 'communicate/examples/unit1-receiver.csv'), path.join(root, 'unit1-receiver.csv'));
  const services = [], errors = [], checks = [];
  const run = (name, binary, args) => {
    const log = fs.openSync(path.join(root, name + '.log'), 'w');
    const child = spawn(binary, args, { cwd: root, env: { ...process.env, RCD_WEB_USERNAME: 'admin', RCD_WEB_PASSWORD: 'admin1234' }, stdio: ['ignore', log, log] }); fs.closeSync(log); services.push(child); return child;
  };
  let browser, page;
  try {
    run('agent', managerBinary, ['agent', 'run', '--instance-id', 'communication-agent-isolated', '--executable', communicationBinary,
      '--work-dir', root, '--data-dir', path.join(root, 'agent'), '--http-listen', `127.0.0.1:${agent}`,
      '--communicate-config-file', configFile, '--lower-state-dir', path.join(root, 'state'), '--lower-pki-dir', path.join(root, 'pki'), '--lower-log-dir', path.join(root, 'logs'),
      '--host-release-dir', path.join(root, 'host'), '--maintenance-endpoint', endpoint, '--gateway-instance-id', 'unit1-receiver', '--ready-address', `127.0.0.1:${lower}`]);
    run('manager', managerBinary, ['run', '--data-dir', path.join(root, 'manager'), '--http-listen', `127.0.0.1:${http}`, '--opc-listen', `127.0.0.1:${opc}`, '--opc-advertise-host', '127.0.0.1']);
    await until(async () => (await fetch(base + '/healthz')).ok, 'manager ready');
    browser = await chromium.launch({ headless: true });
    const context = await browser.newContext({ viewport: { width: 1366, height: 768 }, locale: 'zh-CN' });
    async function api(method, url, data, match) {
      const response = await context.request.fetch(base + url, { method, data, headers: { Origin: base, ...(match === undefined ? {} : { 'If-Match': JSON.stringify(match) }) } });
      assert.ok(response.ok(), `${method} ${url}: ${response.status()} ${await response.text()}`);
      return response.json();
    }
    await api('POST', '/api/v1/auth/login', { username: 'admin', password: 'admin1234' }); // public default, disposable database
    await api('POST', '/api/v1/groups', { id: 'sync-isolated', name: '通信配置隔离验收' });
    const sourceValue = await api('POST', '/api/v1/sources', { id: 'communication-isolated', group_id: 'sync-isolated', name: '隔离通信程序', endpoint, security_policy: 'None', security_mode: 'None', enabled: true });
    const sourcePath = '/api/v1/sources/communication-isolated';
    await until(async () => { const s = await api('GET', sourcePath); return s.catalog_state === 'Ready' && s.connection_state === 'Connected'; }, 'source discovery');
    await api('PUT', sourcePath + '/process/binding', { source_revision: sourceValue.revision, agent_url: `http://127.0.0.1:${agent}`, instance_id: 'communication-agent-isolated' }, 0);
    const before = await api('GET', sourcePath + '/process/status');
    assert.equal(before.state, 'running');
    const pointAccess = async (name, writable) => {
      const page = await api('GET', '/api/v1/points?limit=100&query=' + encodeURIComponent(name));
      return page.items?.some(point => point.node.key.identifier === name && point.node.writable === writable);
    };
    await until(() => pointAccess('DATA.Buildings.91UBH.Fire', false), 'initial receive permission');
    await until(() => pointAccess('DATA.Buildings.91UBH.Fire_01', false), 'initial receive Fire_01 permission');
    page = await context.newPage(); page.setDefaultTimeout(30000);
    page.on('pageerror', e => errors.push(e.message));
    await page.goto(base + '/index.html#/sources?operations=communication-isolated');
    await page.getByRole('tab', { name: '配置', exact: true }).click();
    const role = page.getByLabel('本方通信角色', { exact: true });
    await role.waitFor();
    assert.equal(await role.inputValue(), 'unit1');
    assert.equal(await role.getByRole('option', { name: /2号侧.*暂不可选/ }).evaluate(option => option.disabled), true);
    const changeSend = page.getByLabel('值变化触发发送', { exact: true });
    const missing = page.getByLabel('未写入点的处理', { exact: true });
    const expiryEnabled = page.getByLabel('检查发送输入有效期', { exact: true });
    const maxAge = page.getByLabel('OPC输入有效期（ms）', { exact: true });
    assert.equal(await changeSend.inputValue(), 'false');
    assert.equal(await missing.inputValue(), 'fill_normal');
    assert.equal(await expiryEnabled.count(), 0);
    assert.equal(await maxAge.count(), 0);
    assert.equal(await missing.getByRole('option', { name: '按发送方向补齐默认数据' }).count(), 1);
    await changeSend.selectOption('true');
    await missing.selectOption('require_complete');
    await missing.selectOption('fill_normal');
    checks.push("send policies expose only change-trigger and missing-field behavior");
    assert.ok(!fs.readFileSync(configFile, 'utf8').includes('send_on_change = true'));
    await role.selectOption('unit9');
    const baud = page.getByLabel(/波特率/).first(); await baud.fill('57600');
    await role.scrollIntoViewIfNeeded();
    await page.screenshot({ path: path.join(root, 'role-dropdown-and-serial-1366.png') });
    await page.getByRole('button', { name: '校验当前草稿', exact: true }).click();
    await until(() => page.getByRole('button', { name: '保存并申请重启通信程序', exact: true }).isEnabled(), 'valid draft can save');
    assert.match(fs.readFileSync(configFile, 'utf8'), /baud_rate = 28800/);
    checks.push('role/serial preparation and validation do not save or start serial');
    await page.screenshot({ path: path.join(root, 'role-and-serial-1366.png') });
    for (const label of ['串口总开关', '接收数据', '发送数据']) {
      const control = page.getByLabel(label, { exact: true });
      assert.equal(await control.inputValue(), 'true');
      await control.selectOption('false');
    }
    await page.getByRole('button', { name: '校验当前草稿', exact: true }).click();
    await until(() => page.getByRole('button', { name: '保存并申请重启通信程序', exact: true }).isEnabled(), 'explicit disabled test config validated');
    await page.getByRole('button', { name: '保存并申请重启通信程序', exact: true }).click();
    await page.getByRole('button', { name: '重启下级', exact: true }).waitFor();
    const saved = fs.readFileSync(configFile, 'utf8');
    assert.match(saved, /baud_rate = 57600/); assert.match(saved, /transmit_protocol = "unit9-to1-v1"/);
    assert.match(saved, /send_on_change = true/);
    assert.doesNotMatch(saved, /input_expiry_enabled\s*=/);
    assert.ok(!serialEnabled(saved));
    assert.equal((await api('GET', sourcePath + '/process/status')).pid, before.pid);
    checks.push('save updates matched config and point table, waits for explicit restart confirmation');
    await page.getByRole('button', { name: '重启下级', exact: true }).click();
    await page.getByRole('checkbox', { name: /我确认此操作/ }).check();
    await page.getByRole('button', { name: '确认重启进程', exact: true }).click();
    await until(async () => {
      const status = await api('GET', sourcePath + '/process/status');
      return status.state === 'running' && status.pid !== before.pid && status.lifecycle?.state === 'succeeded' && status;
    }, 'safe communication restart');
    await until(async () => { const s = await api('GET', sourcePath); return s.catalog_state === 'Ready' && s.connection_state === 'Connected'; }, 'new role rediscovery');
    await until(() => pointAccess('DATA.Buildings.91UBH.Fire', true), 'same-name point becomes writable');
    await until(() => pointAccess('DATA.Buildings.91UBH.Fire_01', true), 'same-name Fire_01 point becomes writable');
    await until(() => pointAccess('DATA.Buildings.11UBE.Fire', false), 'former transmit point becomes read-only');
    await until(() => pointAccess('DATA.Buildings.11UBE.Fire_01', false), 'former transmit Fire_01 point becomes read-only');
    await page.getByText(/已保存版本已由下级确认生效/).waitFor();
    await page.getByRole('tab', { name: '配置', exact: true }).click();
    await changeSend.waitFor();
    await until(() => changeSend.isEnabled(), 'saved configuration is editable again after returning from process tab');
    assert.equal(await page.getByText(/已恢复本次网页登录期间离开页面前的未保存草稿/).count(), 0);
    assert.equal(await page.getByText(/下级文件已被其他操作修改/).count(), 0);
    assert.equal(await changeSend.inputValue(), 'true');
    assert.equal(await missing.inputValue(), 'fill_normal');
    assert.equal(await expiryEnabled.count(), 0);
    assert.equal(await maxAge.count(), 0);
    await page.screenshot({ path: path.join(root, 'saved-config-applied-1366.png') });
    await page.setViewportSize({ width: 1920, height: 1080 });
    await page.getByLabel('参数显示范围', { exact: true }).selectOption('同步发送');
    await changeSend.evaluate((element) => element.scrollIntoView({ block: 'center' }));
    await page.screenshot({ path: path.join(root, 'send-policies-1920.png') });
    await page.setViewportSize({ width: 1366, height: 768 });
    checks.push('real Agent/Rust maintenance drain, guarded restart and active configuration confirmation');
    checks.push('send-on-change and retained-input policy persist through paired save, role switch and isolated safe restart; default fill remains selected');
    const csv = fs.readFileSync(path.join(root, 'unit1-receiver.csv'), 'utf8');
    assert.match(csv, /DATA\.Buildings\.11UBE\.Fire/); assert.match(csv, /DATA\.Buildings\.11UBE\.Fire_01/); assert.ok(!csv.includes('DATA.Buildings.91UBH.Fire'));
    assert.ok(!serialEnabled(fs.readFileSync(configFile, 'utf8')));
    checks.push('new role receive CSV regenerated; port/task/transmit remain disabled');
    await page.goto(base + '/index.html#/help');
    await page.getByRole('searchbox').first().fill('下拉切换角色');
    await page.getByText('下拉切换角色、自动匹配点表', { exact: true }).first().click();
    await page.getByText(/2号侧对应文档/).waitFor();
    await page.screenshot({ path: path.join(root, 'communication-help-1366.png') });
    checks.push('bundled help opens with role, serial and restart instructions');
    await page.getByRole('searchbox').first().fill('发送期间只保留最新值');
    await page.getByText('发送期间只保留最新值与完成判断', { exact: true }).first().click();
    await page.getByText('transmission_in_progress', { exact: true }).waitFor();
    await page.getByText(/tx_result_unknown=true时停止自动发送/).first().waitFor();
    await page.screenshot({ path: path.join(root, 'tx-completion-help-1366.png') });
    checks.push('bundled help explains latest-only in-flight data, physical completion guards and unknown-result fencing');
    assert.deepEqual(errors, []);
    fs.writeFileSync(path.join(root, 'result.json'), JSON.stringify({ root, base, opc: `opc.tcp://127.0.0.1:${opc}`, checks, errors, serial_enabled: false }, null, 2));
    console.log(JSON.stringify({ root, checks }));
  } catch (error) {
    if (page) { fs.writeFileSync(path.join(root, 'failure-page.txt'), await page.locator('body').innerText()); await page.screenshot({ path: path.join(root, 'failure-page.png') }); }
    throw error;
  } finally {
    if (browser) await browser.close();
    for (const child of services.reverse()) { child.kill('SIGTERM'); await Promise.race([new Promise(resolve => child.once('exit', resolve)), sleep(15000)]); }
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
