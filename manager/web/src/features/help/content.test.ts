import { accessSync, readFileSync } from 'node:fs';
import { URL as NodeURL } from 'node:url';
import { describe, expect, it } from 'vitest';
import { atomicExample, findHelpTopics, helpTopics, searchHelp, transmitExampleFields } from './content';
import { helpTasks } from './manual';
import { helpScreenshots } from './screenshots';
import { helpDetails } from './details';

describe('bundled help contracts', () => {
  it('documents physical communication diagnostics and all parity modes without changing protocol roles', () => {
    const topic=helpTopics.find((t)=>t.id==='communication')!;
    const section=topic.sections.find((s)=>s.title==='串口通信菜单：原始报文、状态与点位')!;
    expect(section.steps?.join(' ')).toContain('布局不匹配');
    for (const phrase of ['上一包', '下一包', '输入来源']) expect(section.steps?.join(' ')).toContain(phrase);
    expect(searchHelp('执行时间线').some((r) => r.topic.id === 'commands')).toBe(true);
    expect(section.steps?.join(' ')).toContain('128条');
    expect(section.steps?.join(' ')).toContain('4096字节');
    expect(topic.links.some((l)=>l.to==='/communication')).toBe(true);
    const parity=topic.sections.find((s)=>s.title==='串口校验方式N、O、E、M、S')!;
    expect(parity.table?.rows.map((r)=>r[0])).toEqual(['none','odd','even','mark','space']);
    expect(searchHelp('communication_diagnostics').some((r)=>r.topic.id==='communication')).toBe(true);
  });
  it('explains legacy Send status strings without inventing state 4 or treating acceptance as ACK', () => {
    const title = '_Send状态码0/1/2/3/4和IDLE';
    const topic = helpTopics.find((item) => item.id === 'commands')!;
    const section = topic.sections.find((item) => item.title === title)!;
    const rows = section.table!.rows;
    expect(rows.map((row) => row[0])).toEqual(['0', '1', '2', '3', '4', 'IDLE / 空字符串']);
    expect(rows.find((row) => row[0] === '0')?.join(' ')).toContain('兼容');
    expect(rows.find((row) => row[0] === '1')?.join(' ')).toContain('00 50 50');
    expect(rows.find((row) => row[0] === '2')?.join(' ')).toContain('FIFO排队');
    expect(rows.find((row) => row[0] === '3')?.join(' ')).toContain('StatusCode');
    expect(rows.find((row) => row[0] === '4')?.[1]).toContain('未定义');
    expect(section.paragraphs?.join(' ')).toContain('Good且Result="1"');
    expect(rows.find((row) => row[0] === 'IDLE / 空字符串')?.join(' ')).toContain('不取消');
    expect(section.paragraphs?.join(' ')).toContain('没有输出参数');
    expect(section.caution).toContain('不是同一套编码');
    expect(searchHelp('0/1/2/3/4').find((item) => item.topic.id === 'commands')?.sections.some((item) => item.title === title)).toBe(true);
  });

  it('links to every current management menu and documents the reviewed secondary workflows', () => {
    const shell = readFileSync(new NodeURL('../../components/AppShell.tsx', import.meta.url), 'utf8');
    const menus = [...shell.matchAll(/\bto: '([^']+)'/g)].map((match) => match[1]).filter((route) => route !== '/help');
    expect(menus.length).toBeGreaterThan(8);
    const linked = new Set(helpTopics.flatMap((topic) => topic.links.map((link) => link.to)));
    for (const route of menus) expect(linked.has(route), `missing menu guide: ${route}`).toBe(true);
    expect(linked.has('/flow'), 'missing topbar monitor guide: /flow').toBe(true);
    const nodes = helpTopics.flatMap((topic) => topic.sections.flatMap((section) => section.nodes ?? []));
    for (const name of ['DefaultSourceId', 'SelectedSourceId', 'AutomaticSelection']) {
      expect(nodes.some((node) => node.name === `ns=3;s=Groups/<组ID>/${name}` && node.access.includes('读写')), `undocumented writable management node: ${name}`).toBe(true);
    }
    for (const [topicId, title] of [
      ['overview-points', '双来源对比、目录筛选和导出'],
      ['groups-sources', '真正改变设备归组前的限制'],
      ['groups-sources', '连接测试、重连并发现和刷新有什么区别'],
      ['selection', '网页切源和修改默认来源的完整入口'],
      ['redundancy', 'OPC客户端参与自动切源及读取差异诊断'],
      ['commands', '按逻辑组发送及独立结果节点'],
      ['commands', '查找、导出与串口发送明细'],
      ['configuration', 'Agent绑定、原作业和配置生效核对'],
      ['logging', '下级本机日志按字节读取与守护输出'],
      ['calculation-rules', '历史恢复按钮与下级模式批量操作'],
      ['system-settings', '证书、存储、健康与监控指标'],
      ['system-settings', '恢复空管理器与导出内容的边界'],
      ['platform', '软件包下载、停用与权限'],
      ['platform', '任务取消、补查和每台机器结果'],
      ['platform', '管理机器绑定与Agent服务恢复'],
      ['communication', '通信程序网页配置中的刷新、超时与串口角色'],
      ['communication', '主配置和点表一起修改：成套配置'],
      ['communication', '下拉切换角色、自动匹配点表'],
      ['communication', '网页修改串口参数并应用'],
      ['platform-hosts', '已登记自定义软件的启停'],
      ['system-settings', '首次登录、改密与忘记密码'],
      ['connect', '来源链路与计算运行诊断节点'],
    ]) expect(helpTopics.find((topic) => topic.id === topicId)?.sections.some((section) => section.title === title), `${topicId}/${title}`).toBe(true);
  });

  it('covers every software and maintenance responsibility without adding execution links', () => {
    const all = JSON.stringify(helpTopics);
    for (const name of ['Semaphore', 'Ansible', 'RCD Agent', '串口通信程序', '采集程序', 'OPC 管理端']) expect(all).toContain(name);
    const platform = helpTopics.find((topic) => topic.id === 'platform')!;
    expect(platform.category).toBe('软件维护升级');
    for (const phrase of ['上传软件包', '首次安装', '恢复', '命令记录', '人为停止', 'command_interval_ms']) expect(all).toContain(phrase);
    expect(new Set(helpTopics.map((topic) => topic.id)).size).toBe(helpTopics.length);
    for (const topic of helpTopics) for (const link of topic.links) expect(link.to).toMatch(/^\/(settings|workbench|sources|communication|points|groups|calculations|commands|device-versions|lower-logs|operations|flow)?(\?tab=[a-z-]+)?$/);
  });

  it('matches the complete manager 4840 receive/send underscore node names and keeps dot JSON fields in the client guide', () => {
    const guide = readFileSync(new NodeURL('../../../../../communicate/docs/opc-client-guide.md', import.meta.url), 'utf8');
    const topic = helpTopics.find((item) => item.id === 'communication')!;
    for (const [from, to, title, count] of [
      ['## 3.', '## 4.', '接收点：只读，共 26 项', 26],
      ['## 4.', '## 5.', '发送输入：读写，共 74 项', 74],
    ] as const) {
      const part = guide.split(from)[1].split(to)[0];
      const expected = [...part.matchAll(/^\| \d+ \| `([^`]+)` \| (UInt32|String) \|/gm)].map((match) => [match[1].replaceAll('.', '_'), match[2]]);
      const actual = topic.sections.find((section) => section.title === title)!;
      expect(expected).toHaveLength(count);
      expect(actual.nodes?.map((node) => [node.name.replace('ns=2;s=', ''), node.type])).toEqual(expected);
      expect(actual.nodes?.every((node) => !node.name.includes('.'))).toBe(true);
    }
    const connect = helpTopics.find((item) => item.id === 'connect')!;
    expect(connect.sections.some((section) => section.nodes?.some((node) => node.name === 'ns=2;s=DATA_Buildings_91UBH_Fire'))).toBe(true);
    expect(connect.sections.some((section) => section.nodes?.some((node) => node.name === 'ns=2;s=DATA_Buildings_91UBH_Fire_01'))).toBe(true);
    expect(connect.sections.some((section) => section.nodes?.some((node) => node.name.includes('DATA.')))).toBe(false);
    const original = guide.match(/### 7\.2[\s\S]*?```json\s+([\s\S]*?)```/);
    expect(original).not.toBeNull();
    const fields = JSON.parse(original![1]).fields;
    expect(Object.keys(transmitExampleFields).sort()).toEqual(Object.keys(fields).sort());
  });

  it('keeps the atomic example complete, typed and separate from session selection revision', () => {
    const value = JSON.parse(atomicExample);
    expect(Object.keys(value)).toEqual(['revision', 'fields']);
    expect(value.revision).toBe(0);
    expect(Object.keys(value.fields)).toHaveLength(74);
    expect(value.fields['DATA.AKONs.1CYE18GH204.HW']).toMatch(/^[0-9A-F]{1938}$/);
    expect(value.fields['DATA.PumpStationCtrl']).toMatch(/^[0-9A-F]{16}$/);
    expect(value.fields).not.toHaveProperty('DATA.Header.nBlock.z');
    for (const [name, field] of Object.entries(value.fields)) {
      if (name.endsWith('.Fire')) expect(field).toBe(10);
      if (name.endsWith('.Fire_01')) expect(field).toBe(2231371264);
    }
    const fireSection = helpTopics.find((topic) => topic.id === 'communication')!.sections.find((section) => section.title === 'Fire 五字节拆分与参考值')!;
    expect(fireSection.table?.rows).toHaveLength(8);
    const fireTableText = fireSection.table!.rows.map((row) => row.join(' ')).join('\n');
    for (const expectedValue of ['2231371264', '2281703168', '3355444992', '2248150016', '2785020928', '2181042688', '3254784512', '2231370752']) {
      expect(fireTableText).toContain(expectedValue);
    }
    const selection = JSON.stringify(helpTopics.find((topic) => topic.id === 'selection'));
    expect(selection).toContain('UInt64');
    expect(selection).toContain('BadInvalidState');
    expect(selection).toContain('不是发送快照 revision');
  });

  it('searches literal terms in nodes, content and examples with category intersection', () => {
    expect(findHelpTopics('TRANSMITSNAPSHOT').map((topic) => topic.id)).toContain('communication');
    expect(findHelpTopics('command_interval_ms').map((topic) => topic.id)).toContain('commands');
    expect(findHelpTopics('上传 软件包', '软件维护升级').map((topic) => topic.id)).toEqual(['platform', 'platform-hosts']);
    expect(findHelpTopics('DATA.Buildings.91UBH.Fire').length).toBeGreaterThan(0);
    expect(findHelpTopics('DATA.Buildings.91UBH.Fire_01').length).toBeGreaterThan(0);
    expect(findHelpTopics('[').length).toBeGreaterThan(0);
    expect(findHelpTopics('<script>不存在</script>')).toEqual([]);
    expect(findHelpTopics('', '不存在的分类')).toEqual([]);
  });

  it('finds the send-policy workflow and documents configurable fallback without weakening atomic writes', () => {
    const topic = helpTopics.find((item) => item.id === 'communication')!;
    const title = '网页选择变化发送和缺项补齐';
    for (const query of ['send_on_change', 'missing_input_policy']) {
      const found = searchHelp(query, 'OPC 接入').find((item) => item.topic.id === 'communication');
      expect(found?.sections.some((section) => section.title === title), query).toBe(true);
    }
    const workflow = topic.sections.find((section) => section.title === title)!;
    expect(workflow.steps?.[0]).toContain('运维 → 配置');
    expect(workflow.steps?.[1]).toContain('仍等待对方帧结束');
    expect(workflow.steps?.[2]).toContain('未收到任何客户端输入');
    expect(workflow.steps?.[2]).toContain('不是设备正常观测');
    expect(workflow.examples?.[0].text).toContain('missing_input_policy = "fill_normal"');
    expect(workflow.examples?.[0].text).not.toContain('input_expiry_enabled');
    const rows = topic.sections.find((section) => section.title === '通信程序网页配置中的刷新、超时与串口角色')!.table!.rows;
    expect(rows.find((row) => row[0] === 'send_on_change')?.[1]).toContain('默认false');
    expect(rows.find((row) => row[0] === 'missing_input_policy')?.[1]).toContain('默认fill_normal');
    expect(rows.find((row) => row[0] === 'input_expiry_enabled')).toBeUndefined();
    const atomic = topic.sections.find((section) => section.title === '推荐：整包原子提交')!;
    expect(atomic.steps?.join(' ')).toContain('原子提交仍严格要求完整字段');
    expect(atomic.caution).toContain('持续发送');
    const monitor = topic.sections.find((section) => section.title === '如何确认发送状态')!.paragraphs!.join(' ');
    expect(monitor).toContain('false而send_ready=true');
    expect(monitor).toContain('filled_inputs');
    expect(monitor).toContain('不证明串口已打开');
    // Configuration remains in the Operations flow, rather than new OPC write nodes.
    expect(atomic.nodes).toHaveLength(4);
  });

  it('indexes transmit completion states and preserves the latest-only completion workflow', () => {
    const title = '发送期间只保留最新值与完成判断';
    const topic = helpTopics.find((item) => item.id === 'communication')!;
    const section = topic.sections.find((item) => item.title === title)!;
    // The diagnostic table must distinguish idle from an unknown result, even
    // though neither reports an actively progressing transmission.
    expect(section.table?.rows.map((row) => row.slice(0, 2))).toEqual([
      ['idle', 'false'], ['writing', 'true'], ['draining', 'true'], ['not_sent', 'false'], ['uncertain', 'false'],
    ]);
    const unknown = section.table!.rows.find((row) => row[0] === 'uncertain')!;
    expect(unknown[2]).toContain('并非安全排空');
    for (const query of ['transmission_in_progress', 'tx_result_unknown', 'transmit_state']) {
      const result = searchHelp(query, 'OPC 接入').find((item) => item.topic.id === 'communication');
      expect(result?.sections.some((item) => item.title === title), query).toBe(true);
    }
    expect(section.steps).toHaveLength(5);
    expect(section.steps?.[0]).toContain('固定一份完整发送报文');
    expect(section.steps?.[1]).toContain('仅覆盖最新待发快照');
    expect(section.steps?.[2]).toContain('输出队列为0后');
    expect(section.steps?.[3]).toContain('完成后才增加complete_writes');
    expect(section.steps?.[4]).toContain('停止自动发送');
    expect(section.paragraphs?.join(' ')).toContain('软件验证不能代替真实串口验收');
  });

  it('covers the current menus, task entries and related guides without dangling IDs', () => {
    for (const id of Object.keys(helpDetails)) expect(helpTopics.some((topic) => topic.id === id), `orphan details: ${id}`).toBe(true);
    for (const id of ['getting-started', 'flow-monitor', 'overview-points', 'groups-sources', 'redundancy',
      'acquisition', 'calculation-rules', 'state-inputs', 'logging', 'alarms-audit', 'system-settings', 'platform-hosts']) {
      expect(helpTopics.some((topic) => topic.id === id), id).toBe(true);
    }
    for (const topic of helpTopics) {
      expect(new Set(topic.sections.map((section) => section.title)).size).toBe(topic.sections.length);
      expect(topic.sections.length).toBeGreaterThan(0);
      for (const id of topic.related ?? []) expect(helpTopics.some((item) => item.id === id), `${topic.id} -> ${id}`).toBe(true);
    }
    for (const task of helpTasks) expect(helpTopics.some((topic) => topic.id === task.topic)).toBe(true);
  });

  it('locates a matching section and indexes operational verification steps', () => {
    const matches = searchHelp('transmit_settle_guard_ms');
    const acquisition = matches.find((match) => match.topic.id === 'acquisition');
    expect(acquisition?.sections.some((section) => section.title === '采集程序常用参数')).toBe(true);
    expect(searchHelp('能在页面和现场记录中对得上')[0]?.sections[0]?.title).toBe('先确认你要操作哪台机器');
    expect(searchHelp('<script>不存在</script>')).toEqual([]);
    expect(findHelpTopics('64 KiB').some((topic) => topic.id === 'calculation-rules')).toBe(true);
    expect(findHelpTopics('group_default').some((topic) => topic.id === 'state-inputs')).toBe(true);
  });

  it('keeps navigation terminology synced with unified overview, topbar monitor and 3-tab settings', () => {
    for (const topic of helpTopics) {
      expect(topic.links.some((link) => link.to === '/workbench'), `retired route link in ${topic.id}`).toBe(false);
    }
    const flow = helpTopics.find((topic) => topic.id === 'flow-monitor')!;
    expect(flow.links.some((link) => link.to === '/flow')).toBe(true);
    expect(JSON.stringify(flow)).toContain('顶栏右侧');
    expect(JSON.stringify(flow)).toContain('大屏监视');

    const overview = helpTopics.find((topic) => topic.id === 'overview-points')!;
    expect(overview.links.some((link) => link.to === '/')).toBe(true);
    expect(JSON.stringify(overview)).toContain('/workbench');

    const settings = helpTopics.find((topic) => topic.id === 'system-settings')!;
    expect(settings.links.some((link) => link.to === '/settings')).toBe(true);
    for (const id of ['versions-logs', 'platform', 'platform-hosts']) {
      const topic = helpTopics.find((item) => item.id === id)!;
      expect(topic.links.some((link) => link.to === '/settings?tab=diagnostics'), id).toBe(true);
    }
    const settingsText = JSON.stringify(settings);
    for (const tab of ['运行与会话', '安全与配置', '版本与集群']) expect(settingsText).toContain(tab);

    expect(searchHelp('运行与会话').some((item) => item.topic.id === 'system-settings')).toBe(true);
    expect(searchHelp('大屏监视').some((item) => item.topic.id === 'flow-monitor')).toBe(true);
    expect(searchHelp('下级来源').some((item) => item.topic.id === 'groups-sources')).toBe(true);
  });

  it('ships every referenced real screenshot, with dates, captions and matching chapter locations', () => {
    for (const [location, shots] of Object.entries(helpScreenshots)) {
      const [id, index] = location.split(':');
      const topic = helpTopics.find((entry) => entry.id === id)!;
      expect(topic.sections[Number(index)]).toBeDefined();
      for (const shot of shots) {
        expect(shot.id).toMatch(/^(manager|platform)-[a-z-]+$/);
        expect(Number.isFinite(Date.parse(shot.capturedAt))).toBe(true);
        expect(shot.points.length).toBeGreaterThan(0);
        const image = new NodeURL(`../../../public/help/screenshots/${shot.id}.jpg`, import.meta.url);
        expect(() => accessSync(image)).not.toThrow();
        expect(readFileSync(image).subarray(0, 3).toString('hex')).toBe('ffd8ff');
      }
    }
  });
});
