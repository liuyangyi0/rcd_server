// Remote46 only. Real isolated manager backend; live mode permits reads and dialog cancellation only.
const fs = require('node:fs');
const path = require('node:path');
const crypto = require('node:crypto');
const assert = require('node:assert/strict');
const { chromium } = require(process.env.RCD_PLAYWRIGHT_MODULE || 'playwright');
(async () => {
  const [mode, base, output] = process.argv.slice(2);
  assert.ok(['isolated', 'live'].includes(mode));
  const url = new URL(base);
  assert.ok(mode === 'isolated' ? url.hostname === '127.0.0.1' && Number(url.port) > 10000 : ['192.168.10.30', '192.168.10.58', '192.168.10.46'].includes(url.hostname) && url.port === '8087');
  assert.ok(path.isAbsolute(output) && !fs.existsSync(output)); fs.mkdirSync(output, { mode: 0o700 });
  let raw = ''; for await (const chunk of process.stdin) raw += chunk;
  const credentials = JSON.parse(raw); raw = '';
  const browser = await chromium.launch({ headless: true });
  const viewport = mode === 'isolated' ? { width: 1366, height: 768 } : { width: 1920, height: 1080 };
  const context = await browser.newContext({ viewport, locale: 'zh-CN', timezoneId: 'Asia/Shanghai', acceptDownloads: true, serviceWorkers: 'block' });
  const page = await context.newPage(); page.setDefaultTimeout(18000);
  const rows = [], errors = [], requests = [], blocked = [], inventory = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('request', req => { const u = new URL(req.url()); if (u.pathname.startsWith('/api/') || u.pathname === '/events') requests.push({ method: req.method(), path: u.pathname, query: u.search }); });
  await context.route('**/*', async route => {
    const req = route.request(), u = new URL(req.url());
    if (u.origin !== base) { blocked.push({ method: req.method(), path: u.href }); return route.abort(); }
    if (mode === 'live' && !['GET', 'HEAD'].includes(req.method()) && !['/api/v1/auth/login'].includes(u.pathname)) {
      blocked.push({ method: req.method(), path: u.pathname }); return route.abort();
    }
    await route.continue();
  });
  const record = async (control, expected, fn) => {
    try { const observed = await fn(); rows.push({ environment: mode === 'isolated' ? '46隔离真实管理端' : `${url.hostname}线上只读`, control, expected, observed: observed || expected, result: 'pass' }); }
    catch (e) { rows.push({ environment: mode, control, expected, observed: e.message, result: 'fail' }); await page.screenshot({ path: path.join(output, `failure-${rows.length}.png`) }).catch(() => {}); throw e; }
    finally { fs.writeFileSync(path.join(output, 'matrix.json'), JSON.stringify(rows, null, 2)); }
  };
  const login = async password => {
    await page.getByLabel('账号', { exact: true }).fill('admin');
    await page.getByLabel('密码', { exact: true }).fill(password);
    await page.getByRole('button', { name: '登录', exact: true }).click();
  };
  const goto = async route => { await page.goto(base + '/#/' + route); await page.getByRole('navigation', { name: '主导航', exact: true }).waitFor(); };
  const download = async locator => {
    const [item] = await Promise.all([page.waitForEvent('download'), locator.click()]);
    const file = await item.path(); const data = fs.readFileSync(file);
    const info = { filename: item.suggestedFilename(), bytes: data.length, sha256: crypto.createHash('sha256').update(data).digest('hex') };
    assert.ok(data.length); await item.delete(); return info;
  };
  try {
    await page.goto(base + '/#/settings');
    if (mode === 'isolated') await record('登录：错误密码', '拒绝错误密码，仍显示登录表单', async () => {
      const response = page.waitForResponse(r => r.url().endsWith('/api/v1/auth/login') && r.request().method() === 'POST');
      await login(crypto.randomBytes(12).toString('hex')); assert.equal((await response).status(), 401);
      await page.getByRole('alert').waitFor(); return 'HTTP 401及可见错误提示';
    });
    await record('登录', '成功登录并进入管理页面', async () => { await login(credentials.manager); await page.getByRole('navigation', { name: '主导航', exact: true }).waitFor(); });
    await record('收起导航／展开导航', '切换导航布局且保留当前页面', async () => { await page.getByRole('button', { name: '收起导航', exact: true }).click(); await page.getByRole('button', { name: '展开导航', exact: true }).click(); });
    await record('修改密码→取消', '显示原密码、新密码及确认输入；取消不提交', async () => {
      const n = requests.length; await page.getByRole('button', { name: '修改密码', exact: true }).click();
      await page.getByLabel('原密码', { exact: true }).waitFor(); await page.getByRole('button', { name: '取消', exact: true }).click();
      await page.getByRole('navigation', { name: '主导航', exact: true }).waitFor(); assert.ok(!requests.slice(n).some(x => x.path.endsWith('/auth/password')));
    });
    await record('退出登录→取消', '确认框取消后仍保留登录状态且不提交退出', async () => {
      const n = requests.length; page.once('dialog', d => d.dismiss()); await page.getByRole('button', { name: '退出登录', exact: true }).click();
      await page.waitForTimeout(100); assert.ok(!requests.slice(n).some(x => x.path.endsWith('/auth/logout')));
    });
    if (mode === 'isolated') await record('运行总览：首次配置向导→取消', '空参数不能提交；安全选项显示；取消不创建组或来源', async () => {
      await goto(''); await page.getByRole('button', { name: '首次配置', exact: true }).click();
      const dialog = page.getByRole('dialog', { name: '首次配置向导', exact: true });
      assert.ok(await dialog.getByRole('button', { name: '创建并开始连接', exact: true }).isDisabled());
      await dialog.getByRole('checkbox').check(); await dialog.getByLabel('用户名（留空为匿名）', { exact: true }).waitFor();
      const n = requests.length; await dialog.getByRole('button', { name: '取消', exact: true }).click();
      assert.ok(!requests.slice(n).some(x => x.method !== 'GET'));
    });
    const routes = ['', 'groups', 'sources', 'points', 'device-versions', 'calculations', 'commands', 'lower-logs', 'operations', 'settings', 'help'];
    for (const route of routes) {
      await record(`主导航：${route || '运行总览'}`, '打开对应页面且主要内容加载', async () => {
        const link = page.getByRole('navigation', { name: '主导航', exact: true }).locator(`a[href="#/${route}"]`);
        await link.click(); await page.locator('.page').first().waitFor(); await page.waitForTimeout(250);
        assert.equal(new URL(page.url()).hash.split('?')[0], '#/' + route);
        inventory.push({ route, controls: await page.locator('button,a.button,summary,input[type=file],select').evaluateAll(els => els.map(e => ({ label: e.getAttribute('aria-label') || e.textContent?.trim() || e.getAttribute('title') || '', tag: e.tagName, disabled: Boolean(e.disabled), href: e.getAttribute('href') }))) });
      });
    }
    await goto('settings');
    await record('系统信息：刷新', '重新读取系统、组、Session及概览', async () => { const response = page.waitForResponse(r => r.url().includes('/api/v1/system') && r.request().method() === 'GET'); await page.getByRole('button', { name: '刷新', exact: true }).click(); assert.ok((await response).ok()); });
    await record('导出配置 JSON', '下载有效JSON且不含密码字段', async () => {
      const [item] = await Promise.all([page.waitForEvent('download'), page.getByRole('link', { name: '导出配置 JSON', exact: true }).click()]);
      const data = JSON.parse(fs.readFileSync(await item.path(), 'utf8')); assert.ok(Array.isArray(data.groups) && Array.isArray(data.sources));
      assert.ok(data.sources.every(x => !('password' in x))); await item.delete(); return `配置JSON：${data.groups.length}组、${data.sources.length}来源`;
    });
    await record('下载诊断包', '获得非空诊断下载，不保存现场数据到测试报告', async () => download(page.getByRole('link', { name: '下载诊断包', exact: true })));
    await record('打开 Prometheus 指标', '打开只读指标页并返回', async () => { const [popup] = await Promise.all([page.waitForEvent('popup'), page.getByRole('link', { name: '打开 Prometheus 指标', exact: true }).click()]); await popup.waitForLoadState(); assert.ok((await popup.textContent('body')).includes('rcd_')); await popup.close(); });
    const versions = page.getByRole('region', { name: '软件版本总览' });
    await record('软件版本：刷新版本', '重新获取版本列表', async () => { const response = page.waitForResponse(r => r.url().includes('/api/v1/software-versions')); await versions.getByRole('button', { name: '刷新版本', exact: true }).click(); assert.ok((await response).ok()); });
    await record('软件版本：查看构建', '展开完整构建信息', async () => { await versions.getByText('查看构建', { exact: true }).first().click(); await versions.locator('details[open]').first().waitFor(); });
    await record('软件版本：组件筛选／搜索／清空', '筛选不存在的版本显示空态并可恢复', async () => { await versions.getByLabel('软件组件筛选').selectOption('agent'); await versions.getByLabel('搜索软件版本').fill('不存在的隔离检索值'); await versions.getByText('没有符合条件的组件', { exact: true }).waitFor(); await versions.getByLabel('搜索软件版本').fill(''); await versions.getByLabel('软件组件筛选').selectOption(''); });
    if (mode === 'isolated') {
      await record('选择配置并预检：错误JSON', '显示解析错误，不写入配置', async () => { const [chooser] = await Promise.all([page.waitForEvent('filechooser'), page.getByRole('button', { name: '选择配置并预检', exact: true }).click()]); await chooser.setFiles({ name: 'invalid.json', mimeType: 'application/json', buffer: Buffer.from('[') }); await page.getByText(/无法读取配置文件/).waitFor(); });
      await record('选择配置并预检：合法配置', '仅预检，组列表仍为空', async () => {
        const document = { schema_version: 1, groups: [{ id: 'button-line', name: '隔离按钮测试组' }], sources: [] };
        const response = page.waitForResponse(r => r.url().endsWith('/api/v1/configuration/import'));
        const [chooser] = await Promise.all([page.waitForEvent('filechooser'), page.getByRole('button', { name: '选择配置并预检', exact: true }).click()]); await chooser.setFiles({ name: 'isolated.json', mimeType: 'application/json', buffer: Buffer.from(JSON.stringify(document)) }); assert.ok((await response).ok());
        await page.getByText(/预检通过/).waitFor(); assert.equal((await (await context.request.get(base + '/api/v1/groups')).json()).length, 0);
      });
      await record('导入到空管理器', '将预检配置写入隔离真实数据库', async () => { const response = page.waitForResponse(r => r.url().endsWith('/api/v1/configuration/import')); await page.getByRole('button', { name: '导入到空管理器', exact: true }).click(); assert.ok((await response).ok()); const groups = await (await context.request.get(base + '/api/v1/groups')).json(); assert.equal(groups[0].id, 'button-line'); });
    }
    await goto('operations');
    await record('告警：刷新与三个标签页', '刷新查询，并切换告警、状态历史及管理审计', async () => { await page.getByRole('button', { name: '刷新', exact: true }).click(); for (const label of ['状态历史', '管理审计', '告警']) { await page.getByRole('tab', { name: label, exact: true }).click(); await page.waitForTimeout(100); } });
    await goto('help');
    await record('帮助：搜索／清除筛选', '显示搜索结果后恢复正文', async () => { await page.getByRole('searchbox').first().fill('状态输入'); await page.getByRole('button', { name: '清除筛选', exact: true }).click(); await page.locator('#help-article-title').waitFor(); });
    await record('帮助：复制本篇链接', '成功提示或提供完整可手动复制的原文', async () => { await page.getByRole('button', { name: '复制本篇链接', exact: true }).click(); await page.waitForTimeout(100); assert.ok(await page.getByRole('button', { name: '复制本篇链接', exact: true }).getByText('已复制').count() || await page.getByRole('textbox', { name: '手动复制：复制本篇链接', exact: true }).count()); });
    await record('帮助：篇内目录', '跳转章节并改变URL章节参数', async () => { await page.getByRole('navigation', { name: '本篇目录', exact: true }).getByRole('button').last().click(); await page.waitForURL(u => u.hash.includes('section=')); });
    await record('帮助：打印本篇', '触发打印事件；不向物理打印机发送作业', async () => { await page.evaluate(() => { window.__printCalls = 0; window.print = () => window.__printCalls++; }); await page.getByRole('button', { name: '打印本篇', exact: true }).click(); assert.equal(await page.evaluate(() => window.__printCalls), 1); });
    await record('移动导航：打开／关闭', '窄屏导航可打开并通过按钮关闭', async () => { await page.setViewportSize({ width: 390, height: 844 }); await page.getByRole('button', { name: '打开导航', exact: true }).click(); await page.getByRole('button', { name: '关闭导航', exact: true }).first().click(); await page.setViewportSize(viewport); });
    await record('数据流：管线／矩阵／暂停／播放／全屏', '免登录只读视图切换、暂停恢复及全屏生效', async () => {
      await page.goto(base + '/#/flow'); await page.getByRole('heading', { name: 'RCD 数据流监视', exact: true }).waitFor();
      await page.getByRole('button', { name: '矩阵', exact: true }).click(); assert.equal(await page.getByRole('button', { name: '矩阵', exact: true }).getAttribute('aria-pressed'), 'true');
      await page.getByRole('button', { name: '管线', exact: true }).click(); await page.getByRole('button', { name: '暂停动画', exact: true }).click(); await page.getByRole('button', { name: '播放', exact: true }).click();
      await page.getByRole('button', { name: '全屏', exact: true }).click(); await page.waitForFunction(() => document.fullscreenElement); await page.evaluate(() => document.exitFullscreen());
    });
    if (mode === 'isolated') {
      await goto('settings'); const newPassword = crypto.randomBytes(18).toString('hex');
      await record('修改密码：确认不一致', '客户端拒绝，未发起密码修改请求', async () => { await page.getByRole('button', { name: '修改密码', exact: true }).click(); await page.getByLabel('原密码', { exact: true }).fill(credentials.manager); await page.getByLabel('新密码（至少 8 字节）', { exact: true }).fill(newPassword); await page.getByLabel('确认新密码', { exact: true }).fill('different'); const n = requests.length; await page.getByRole('button', { name: '保存密码', exact: true }).click(); await page.getByText('两次输入的新密码不一致。', { exact: true }).waitFor(); assert.ok(!requests.slice(n).some(x => x.path.endsWith('/auth/password'))); });
      await record('保存密码→重新登录', '真实隔离后端修改成功，旧会话退出并用新密码登录', async () => { await page.getByLabel('确认新密码', { exact: true }).fill(newPassword); const response = page.waitForResponse(r => r.url().endsWith('/api/v1/auth/password')); await page.getByRole('button', { name: '保存密码', exact: true }).click(); assert.ok((await response).ok()); await page.getByRole('button', { name: '登录', exact: true }).waitFor(); await login(newPassword); await page.getByRole('navigation', { name: '主导航', exact: true }).waitFor(); });
      await record('退出登录→确认→免登录监视', '退出后管理页要求登录，但监视页仍可打开', async () => { page.once('dialog', d => d.accept()); await page.getByRole('button', { name: '退出登录', exact: true }).click(); await page.getByRole('button', { name: '登录', exact: true }).waitFor(); await page.getByRole('link', { name: '免登录查看数据流监视 →', exact: true }).click(); await page.getByRole('heading', { name: 'RCD 数据流监视', exact: true }).waitFor(); });
    }
    assert.deepEqual(errors, []); assert.deepEqual(blocked, []);
    fs.writeFileSync(path.join(output, 'result.json'), JSON.stringify({ passed: true, mode, cases: rows.length, rows, inventory, errors, blocked, requests }, null, 2));
    console.log(JSON.stringify({ passed: true, mode, base, cases: rows.length }));
  } finally { fs.writeFileSync(path.join(output, 'inventory.json'), JSON.stringify(inventory, null, 2)); await browser.close(); }
})().catch(e => { console.error(e); process.exitCode = 1; });
