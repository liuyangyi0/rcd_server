// Run on 46. Live mode is read-only; isolated mode only writes a fresh loopback
// project's software definitions and inert packages, never tasks or host setup.
const { liveDevice } = require('./browser_live_checks.cjs');
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const assert = require('node:assert/strict');

(async () => {
  const [mode, output, state, packagePath] = process.argv.slice(2);
  assert.ok(['live', 'isolated'].includes(mode));
  assert.ok(path.isAbsolute(output) && !fs.existsSync(output));
  const credentials = mode === 'live' ? JSON.parse(fs.readFileSync(0, 'utf8'))
    : JSON.parse(fs.readFileSync(path.join(state, 'browser-credentials.json'), 'utf8'));
  const base = mode === 'live' ? 'http://127.0.0.1:3000' : credentials.url;
  if (mode === 'isolated') assert.match(base, /^http:\/\/127\.0\.0\.1:\d+$/);
  fs.mkdirSync(output, { recursive: false, mode: 0o700 });
  const browser = await chromium.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: 1366, height: 900 }, locale: 'zh-CN', acceptDownloads: true });
  const page = await context.newPage(); page.setDefaultTimeout(15000);
  const cases = [], requests = [], pageErrors = [], blocked = [], inventory = [], clicks = [];
  await page.exposeFunction('recordRcdButtonClick', value => clicks.push(value));
  await page.addInitScript(() => {
    document.addEventListener('click', event => {
      const node = event.target.closest('button,[role="button"]');
      if (node) window.recordRcdButtonClick({ page: location.pathname, label: node.getAttribute('aria-label') || node.innerText.trim(), title: node.getAttribute('title') || '' });
    }, true);
  });
  page.on('pageerror', error => pageErrors.push(error.message));
  let project = 1;
  const record = (id, button, expected, actual, status = 'passed') => {
    cases.push({ id, button, expected, actual, status, layer: mode === 'live' ? 'live-readonly' : 'isolated-native-backend' });
    fs.writeFileSync(path.join(output, 'progress.json'), JSON.stringify(cases, null, 2));
    console.log(JSON.stringify({ id, button, status }));
  };
  const test = async (id, button, expected, action) => {
    try { const actual = await action(); record(id, button, expected, actual || '点击后观察到预期结果'); }
    catch (error) { record(id, button, expected, error.message, 'failed'); }
  };
  const button = (scope, text) => scope.getByRole('button', { name: text, exact: true });
  const dialog = text => page.getByRole('dialog').filter({ hasText: text });
  const clickRead = async (scope, label, suffix) => {
    const result = page.waitForResponse(r => r.request().method() === 'GET' && new URL(r.url()).pathname.endsWith(suffix));
    await button(scope, label).click(); assert.ok((await result).ok());
  };
  const select = async (scope, label, option) => {
    await scope.getByLabel(label, { exact: true }).click();
    await page.getByRole('option', { name: option, exact: true }).click();
  };
  const collect = async name => inventory.push({ page: name, buttons: await page.getByRole('button').evaluateAll(nodes => nodes.filter(n => n.getClientRects().length).map(n => ({ label: n.textContent.trim(), disabled: n.disabled, title: n.getAttribute('title') || '' }))) });
  try {
    await page.route('**/api/**', async route => {
      const req = route.request(), p = new URL(req.url()).pathname;
      requests.push({ method: req.method(), path: p });
      const auth = req.method() === 'POST' && ['/api/auth/login', '/api/auth/logout'].includes(p);
      const isolatedPackage = mode === 'isolated' && (p.endsWith('/rcd/packages') && req.method() === 'POST'
        || /\/rcd\/packages\/[^/]+\/enabled$/.test(p) && req.method() === 'PUT'
        || p.endsWith('/rcd/applications') && req.method() === 'POST');
      if (req.method() !== 'GET' && !auth && !isolatedPackage) {
        blocked.push({ method: req.method(), path: p }); return route.abort();
      }
      return route.continue();
    });
    await test('AUTH-01', '登录', '使用输入凭据进入平台；不创建任务', async () => {
      await page.goto(base + '/auth/login');
      await page.getByTestId('auth-username').fill(mode === 'live' ? 'admin' : credentials.auth);
      await page.getByTestId('auth-password').fill(credentials.password);
      credentials.password = '';
      await Promise.all([page.waitForResponse(r => r.url().endsWith('/api/auth/login') && r.status() === 204), page.getByTestId('auth-signin').click()]);
      await page.waitForURL(url => !url.pathname.startsWith('/auth/'));
    });
    if (mode === 'isolated') {
      const response = await context.request.post(base + '/api/projects', { data: { name: '逐按钮原生包与软件登记', alert: false, max_parallel_tasks: 1 }, headers: { Origin: base } });
      assert.ok(response.ok()); project = (await response.json()).id;
    }
    const api = `/api/project/${project}/rcd`, url = `${base}/project/${project}/rcd`;
    const get = async suffix => { const r = await context.request.get(base + api + suffix); assert.ok(r.ok()); return r.json(); };
    await page.goto(url + '/devices'); await page.getByRole('heading', { name: '设备与版本', exact: true }).waitFor();
    await collect('设备与版本');
    await test('DEV-01', '刷新列表', '仅GET读取已有设备快照', () => clickRead(page, '刷新列表', '/rcd/devices'));
    await test('DEV-02', '查询/清除筛选', '不存在关键字显示空态；清除后恢复已有设备', async () => {
      await page.getByLabel('搜索设备名称或 IP', { exact: true }).fill('button-no-such-host-20261028');
      await clickRead(page, '查询', '/rcd/devices');
      await page.getByText('没有符合筛选条件的设备', { exact: true }).waitFor();
      await button(page, '清除筛选').click();
      await page.getByLabel('搜索设备名称或 IP', { exact: true }).evaluate(n => { if (n.value) throw Error('filter not cleared'); });
    });
    await test('DEV-03', '每页条数/分页边界', '可选50；第一页上页不可用', async () => {
      await select(page, '每页条数', '50'); assert.ok(await button(page, '上一页').isDisabled());
      await select(page, '每页条数', '20');
    });
    await test('DEV-04', '接入与首装记录→查询记录/刷新记录/关闭记录', '只读查询并能关闭，不登记主机', async () => {
      await button(page, '接入与首装记录').click(); const d = page.getByTestId('host-setup-records');
      await clickRead(d, '刷新记录', '/rcd/host-setups');
      await d.getByLabel('搜索主机或作业编号', { exact: true }).fill('button-no-record');
      await clickRead(d, '查询记录', '/rcd/host-setups');
      await button(d, '关闭记录').click(); await d.waitFor({ state: 'hidden' });
    });
    await test('DEV-05', '添加主机→关闭', '未填目标和确认时禁止登记；关闭不发请求', async () => {
      await button(page, '添加主机').click(); const d = page.locator('.host-enrollment');
      await d.getByLabel('SSH登录账号', { exact: true }).waitFor();
      assert.ok(await button(d, '登记并获取主机指纹').isDisabled());
      if (await button(d, '重新读取接入选项').isVisible()) await clickRead(d, '重新读取接入选项', '/rcd/host-setups/options');
      await button(d, '关闭').click(); await d.waitFor({ state: 'hidden' });
    });
    const devices = (await get('/devices?page_size=100')).items;
    const target = mode === 'live' ? liveDevice(devices, '46') : devices[0];
    if (target) {
      await page.goto(url + '/devices'); await page.getByRole('heading', { name: '设备与版本', exact: true }).waitFor();
      await test('DEV-06', '查看详情/刷新详情', '打开指定主机并GET刷新对应ID，不新巡检', async () => {
        await page.locator('tbody tr').filter({ hasText: target.address }).getByRole('button', { name: '查看详情', exact: true }).click();
        await clickRead(page.locator('.details'), '刷新详情', `/rcd/devices/${target.id}`);
        await page.getByRole('heading', { name: '主机资源快照', exact: true }).waitFor();
      });
      await test('DEV-07', '管理机器绑定→取消', '显示固定目标；取消不保存绑定', async () => {
        await button(page.locator('.details'), '管理机器绑定').click(); const d = dialog('统一机器绑定');
        assert.ok(await d.getByLabel('Agent 稳定 ID（只读检查确认）', { exact: true }).getAttribute('readonly') !== null);
        await button(d, '取消').click(); await d.locator('.v-card').waitFor({ state: 'hidden' });
      });
      for (const component of ['下级 OPC', 'OPC 管理端', 'RCD Agent', '串口通信程序']) {
        const section = page.locator('.component-detail').filter({ has: page.getByRole('heading', { name: component, exact: true }) });
        await test('DEV-HISTORY-' + component, component + '：版本历史', 'GET对应组件历史；当前版本恢复不可执行', async () => {
          const history = button(section, '版本历史');
          if (!await history.count()) return '未安装：无历史入口，条件正确';
          await history.click(); await section.getByText(/安装记录|没有此组件/).first().waitFor();
          await collect('组件历史：' + component);
        });
      }
      for (const action of ['停止', '重启']) {
        await test('DEV-CONTROL-' + action, '管理端' + action + '→取消', '打开确认，未勾暂停时确认禁用；取消不启停', async () => {
          const section = page.locator('.component-detail').filter({ has: page.getByRole('heading', { name: 'OPC 管理端', exact: true }) });
          const control = button(section, action);
          if (await control.isDisabled()) return '当前状态不允许，按钮禁用并保留原因';
          await control.click(); const d = dialog(action + ' OPC 管理端');
          assert.ok(await button(d, '确认' + action).isDisabled()); await button(d, '取消').click();
        });
      }
      await test('DEV-08', '关闭详情', '抽屉关闭', async () => { await button(page.locator('.details'), '关闭详情').click(); await page.locator('.details').waitFor({ state: 'hidden' }); });
    } else record('DEV-CONDITIONAL', '设备详情/历史/服务控制', '需要已登记设备', '新隔离项目没有设备；交由明确HTTP fixture场景覆盖', 'not-applicable');
    await page.goto(url + '/packages'); await page.getByRole('heading', { name: '软件包', exact: true }).waitFor();
    await collect('软件包');
    await test('PKG-01', '刷新列表/查询', 'GET包列表，搜索空态可恢复', async () => {
      await clickRead(page, '刷新列表', '/rcd/packages'); await page.getByLabel('搜索版本或发布编号', { exact: true }).fill('button-no-package');
      await clickRead(page, '查询', '/rcd/packages'); await page.getByText('没有符合条件的软件包', { exact: true }).waitFor();
      await page.getByLabel('搜索版本或发布编号', { exact: true }).fill(''); await clickRead(page, '查询', '/rcd/packages');
    });
    await test('PKG-02', '上传软件包/格式帮助/关闭', '错误文件本地阻止上传，帮助展开，关闭不上传', async () => {
      await button(page, '上传软件包').click(); const d = dialog('上传软件包');
      await d.getByText('没有发布包？查看格式和生成方式', { exact: true }).click(); await d.getByText(/--binary及--metadata/).waitFor();
      await d.locator('input[type=file]').setInputFiles({ name: 'wrong.zip', mimeType: 'application/zip', buffer: Buffer.from('not a package') });
      assert.ok(await button(d, '上传并校验').isDisabled()); await button(d, '关闭').click();
    });
    await test('APP-01', '添加软件种类/登记校验/关闭', '保留空表单校验，内置ID不能覆盖', async () => {
      await button(page, '添加软件种类').click(); const d = page.locator('.software-definitions');
      assert.ok(await button(d, '登记软件种类').isDisabled());
      await d.getByLabel('软件种类ID', { exact: true }).fill('manager');
      await d.getByText('不能覆盖内置组件。', { exact: true }).waitFor(); await button(d, '关闭').click();
    });
    if (mode === 'isolated') {
      await test('APP-02', '登记软件种类→上传该软件的版本包', '真实后端保存测试软件定义，不安装/启动', async () => {
        await button(page, '添加软件种类').click(); const d = page.locator('.software-definitions');
        await d.getByLabel('软件种类ID', { exact: true }).fill('button-check');
        await d.getByLabel('显示名称', { exact: true }).fill('按钮验收软件');
        await d.getByText('已确认软件支持SIGTERM正常退出；平台不核实其设备事务排空', { exact: true }).click();
        await button(d, '登记软件种类').click(); await d.getByText('已登记软件种类，尚未上传或安装。', { exact: true }).waitFor();
        await button(d, '上传该软件的版本包').click(); await button(dialog('上传软件包'), '关闭').click();
        assert.ok((await get('/applications')).items.some(a => a.component === 'button-check'));
      });
      await test('PKG-NATIVE-01', '上传并校验', '真实后端接受惰性ELF标准测试包，只登记不创建任务', async () => {
        await button(page, '上传软件包').click(); const d = dialog('上传软件包');
        await d.locator('input[type=file]').setInputFiles(packagePath);
        const response = page.waitForResponse(r => r.url().endsWith('/rcd/packages') && r.request().method() === 'POST');
        await button(d, '上传并校验').click(); assert.ok((await response).ok());
        await d.locator('.v-card').waitFor({ state: 'hidden' });
        assert.equal((await get('/operations?page_size=20')).total, 0);
      });
    }
    let packages = (await get('/packages?page_size=100')).items;
    const pkg = packages.find(p => p.enabled && p.manifest.component === 'manager') || packages.find(p => p.enabled) || packages[0];
    if (pkg) {
      await page.goto(url + '/packages');
      await page.getByLabel('搜索版本或发布编号', { exact: true }).fill(pkg.manifest.release_id);
      await clickRead(page, '查询', '/rcd/packages');
      await test('PKG-03', '查看详情/刷新详情', '打开精确包并GET核对，不改revision', async () => {
        await page.locator('tbody tr').filter({ hasText: pkg.manifest.version }).first().getByRole('button', { name: '查看详情', exact: true }).click();
        await clickRead(dialog('软件包详情'), '刷新详情', '/rcd/packages/' + pkg.id);
      });
      await test('PKG-04', '下载软件包', '下载字节SHA与登记包摘要一致', async () => {
        const downloading = page.waitForEvent('download'); await button(dialog('软件包详情'), '下载软件包').click();
        const file = await (await downloading).path(); const hash = crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex');
        assert.equal(hash, pkg.archive_sha256); return '下载SHA一致：' + hash;
      });
      await test('PKG-05', '停用/启用软件包→取消', '二次确认可取消，包启用状态不改变', async () => {
        await button(dialog('软件包详情'), pkg.enabled ? '停用软件包' : '启用软件包').click();
        const confirm = dialog(pkg.enabled ? '停用软件包？' : '重新启用软件包？');
        await button(confirm, '取消').click(); assert.equal((await get('/packages/' + pkg.id)).enabled, pkg.enabled);
      });
      if (mode === 'isolated') {
        for (const enabled of [false, true]) await test('PKG-NATIVE-TOGGLE-' + enabled, enabled ? '启用软件包→确认' : '停用软件包→确认', '真实后端CAS修改包启用状态；不创建任务', async () => {
          await button(dialog('软件包详情'), enabled ? '启用软件包' : '停用软件包').click();
          const confirm = dialog(enabled ? '重新启用软件包？' : '停用软件包？'); await button(confirm, '确认').click();
          await confirm.waitFor({ state: 'hidden' }); assert.equal((await get('/packages/' + pkg.id)).enabled, enabled);
        });
      }
      await test('PKG-06', '选择设备升级→下一步/上一步/取消', '仅导航升级表单，不提交升级', async () => {
        await button(dialog('软件包详情'), '选择设备升级').click(); const d = page.getByRole('dialog').filter({ has: page.locator('.rcd-release-dialog') });
        await button(d, '下一步').click(); await button(d, '刷新设备与兼容性').waitFor();
        await clickRead(d, '刷新设备与兼容性', '/rcd/devices'); await button(d, '上一步').click();
        await d.getByLabel('软件版本', { exact: true }).waitFor(); await button(d, '取消').click();
      });
    }
    await page.goto(url + '/operations'); await collect('操作任务');
    await test('OP-01', '刷新列表/查询', 'GET任务列表与筛选，不重新执行任务', async () => {
      await clickRead(page, '刷新列表', '/rcd/operations');
      await page.getByLabel('搜索主机、IP、版本或编号', { exact: true }).fill('button-no-operation');
      await clickRead(page, '查询', '/rcd/operations');
      await page.getByText('还没有符合条件的操作任务。上传软件包不会自动部署。', { exact: true }).waitFor();
      await page.getByLabel('搜索主机、IP、版本或编号', { exact: true }).fill(''); await clickRead(page, '查询', '/rcd/operations');
    });
    const operations = (await get('/operations?page_size=20')).items;
    if (operations.length) await test('OP-02', '查看过程/刷新任务详情/关闭详情', '读取原任务及阶段，不重新执行', async () => {
      await button(page.locator('tbody tr').first(), '查看过程').click(); const d = page.locator('.details');
      await clickRead(d, '刷新任务详情', '/rcd/operations/' + operations[0].id);
      await d.getByText(/操作编号/).waitFor(); await button(d, '关闭详情').click(); await d.waitFor({ state: 'hidden' });
    });
    // Original upstream administration is read-only here. No template run,
    // schedule creation, credential save, repository change or user mutation.
    await page.goto(`${base}/project/${project}/rcd/devices`);
    await test('ADV-01', '高级管理', '展开原生导航，不启动任务', async () => {
      await page.getByText('高级管理', { exact: true }).click();
      const links = await page.locator('a[href]').evaluateAll(nodes => nodes.map(n => ({ text: n.textContent.trim(), href: n.getAttribute('href') })).filter(n => n.href.startsWith('/project/') && !n.href.includes('/rcd/')));
      fs.writeFileSync(path.join(output, 'advanced-links.json'), JSON.stringify(links, null, 2));
      assert.ok(links.length > 0);
      for (const link of links) {
        await page.goto(base + link.href); await page.waitForLoadState('networkidle');
        const text = await page.locator('body').innerText(); assert.ok(!/404 Page not found/.test(text)); await collect('高级：' + link.text);
      }
      return `已打开${links.length}个原生高级入口；写操作未点击`;
    });
    assert.deepEqual(blocked, []); assert.deepEqual(pageErrors, []);
    const failed = cases.filter(c => c.status === 'failed');
    fs.writeFileSync(path.join(output, 'result.json'), JSON.stringify({ passed: failed.length === 0, mode, cases, clicks, inventory, requests, blocked, page_errors: pageErrors, native_tasks_started: 0, hardware_commands: 0 }, null, 2));
    console.log(JSON.stringify({ passed: failed.length === 0, mode, passed_cases: cases.filter(c => c.status === 'passed').length, failed }));
    if (failed.length) process.exitCode = 1;
  } catch (error) {
    fs.writeFileSync(path.join(output, 'failure.json'), JSON.stringify({ error: error.stack, cases, requests, blocked, page_errors: pageErrors }, null, 2)); throw error;
  } finally { await context.close(); await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
