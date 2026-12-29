import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, useLocation } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api } from '../api/client';
import { calculationApi } from '../api/calculations';
import * as redundancyApi from '../api/redundancy';
import {
  normalizeDeviceVersionPage,
  normalizeGroup,
  normalizeOverview,
  normalizeSession,
  normalizeSource,
  normalizeSystemInfo,
} from '../api/normalizers';
import { queryKeys } from '../api/queries';
import type { RedundancyView } from '../api/redundancy';
import OverviewPage from './OverviewPage';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

const healthyOverview = normalizeOverview({
  manager_state: 'Running',
  total_sources: 0,
  data_quality: { good: 0, bad: 0, total: 0 },
});
const emptyPage = { items: [], total: 0, page: 1, pageSize: 5 };
const calculationStatus = {
  routingMode: 'DefaultSources' as const,
  activeRevision: 1,
  configHash: '',
  ruleCount: 0,
  goodCount: 0,
  badCount: 0,
  defaultRouteRevision: 1,
  lastEvaluationDurationMs: 0,
  pendingRestart: false,
};
const healthySystemInfo = normalizeSystemInfo({
  opc_endpoint: 'opc.tcp://10.0.0.10:4840',
  http_listen: '0.0.0.0:8087',
  certificate: {
    subject: 'CN=RCD Manager',
    valid_now: true,
    days_remaining: 200,
    expiry_warning: false,
    not_after: '2027-01-01T00:00:00Z',
  },
  storage: { disk_free_bytes: 10000 },
  metrics: {},
});

function defaultRedundancyView(groupId: string, overrides?: Partial<RedundancyView['policy']>): RedundancyView {
  return {
    policy: {
      group_id: groupId,
      revision: 1,
      enabled: false,
      default_automatic: false,
      priority: [],
      failure_seconds: 10,
      healthy_seconds: 15,
      cooldown_seconds: 60,
      compare_enabled: false,
      left_source_id: '',
      right_source_id: '',
      difference_seconds: 10,
      absolute_tolerance: 0,
      relative_tolerance: 0,
      max_skew_ms: 5000,
      ...overrides,
    },
    health: [],
    routes: {},
    comparison_state: 'Disabled',
    compared_count: 0,
    skipped_count: 0,
    difference_count: 0,
    differences: [],
    last_switch_reason: '',
    last_error: '',
  };
}

const clients: QueryClient[] = [];

function LocationProbe() {
  const location = useLocation();
  return <span data-testid="router-location" hidden>{location.pathname}{location.search}</span>;
}

function setup() {
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/healthz') {
        return Promise.resolve(jsonResponse({ ok: true, status: 'ok', checks: { database: 'ok', upstream_catalog: 'ok' } }));
      }
      return Promise.resolve(jsonResponse({}));
    }),
  );
  vi.spyOn(api, 'overview').mockResolvedValue(healthyOverview);
  vi.spyOn(api, 'systemInfo').mockResolvedValue(healthySystemInfo);
  vi.spyOn(api, 'groups').mockResolvedValue([]);
  vi.spyOn(api, 'sources').mockResolvedValue([]);
  vi.spyOn(api, 'sessions').mockResolvedValue([]);
  vi.spyOn(api, 'commands').mockResolvedValue(emptyPage);
  vi.spyOn(api, 'alarms').mockResolvedValue(emptyPage);
  vi.spyOn(api, 'deviceVersions').mockResolvedValue(normalizeDeviceVersionPage({ items: [], total: 0 }));
  vi.spyOn(calculationApi, 'status').mockResolvedValue(calculationStatus);
  vi.spyOn(redundancyApi, 'getRedundancy').mockImplementation(async (groupId) => defaultRedundancyView(groupId));

  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  clients.push(client);
  return () => {
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter>
          <OverviewPage />
          <LocationProbe />
        </MemoryRouter>
      </QueryClientProvider>,
    );
    return client;
  };
}

afterEach(() => {
  clients.splice(0).forEach((client) => client.clear());
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('overview confirmation and error states', () => {
  it('renders inactive Session and subscription badges as bad, not active green', async () => {
    const mount = setup();
    vi.mocked(api.sources).mockResolvedValue([
      normalizeSource({
        id: 'offline',
        group_id: 'line',
        connection_state: 'Disconnected',
        session_state: 'Inactive',
        subscription_state: 'Inactive',
        catalog_state: 'Ready',
      }),
    ]);
    mount();
    const badges = await screen.findAllByText('未激活');
    expect(badges).toHaveLength(2);
    for (const badge of badges) expect(badge.closest('.status-badge')).toHaveClass('status-bad');
  });

  it('does not claim all systems are normal when calculation status fails', async () => {
    const mount = setup();
    vi.mocked(calculationApi.status).mockRejectedValue(new Error('计算状态读取失败'));
    mount();
    await screen.findByText('部分运行数据尚未确认');
    expect(screen.getByText('计算状态读取失败')).toBeInTheDocument();
    expect(screen.queryByText('当前无需人工处理')).not.toBeInTheDocument();
  });

  it('does not claim normal device versions when their query fails', async () => {
    const mount = setup();
    vi.mocked(api.deviceVersions).mockRejectedValue(new Error('设备版本读取失败'));
    mount();
    await screen.findByText('部分运行数据尚未确认');
    expect(screen.queryByText('当前无需人工处理')).not.toBeInTheDocument();
  });

  it('marks a failed cached overview unknown instead of keeping a green running summary', async () => {
    const mount = setup();
    vi.mocked(api.overview).mockRejectedValue(new Error('概览读取失败'));
    const client = clients[clients.length - 1];
    client.setQueryData(queryKeys.overview, healthyOverview);
    mount();
    const strip = within(screen.getByLabelText('运行态势'));
    await waitFor(() => expect(strip.getByText('状态未知')).toBeInTheDocument());
    expect(strip.queryByText('运行中')).not.toBeInTheDocument();
    expect(strip.queryByText('0 个异常')).not.toBeInTheDocument();
    expect(screen.getByText(/上次概览确认/)).toBeInTheDocument();
  });

  it('shows independent source/session/command failures instead of empty-state claims', async () => {
    const mount = setup();
    vi.mocked(api.sources).mockRejectedValue(new Error('来源读取失败'));
    vi.mocked(api.sessions).mockRejectedValue(new Error('会话读取失败'));
    vi.mocked(api.commands).mockRejectedValue(new Error('命令读取失败'));
    vi.mocked(api.groups).mockRejectedValue(new Error('分组读取失败'));
    mount();
    await screen.findByText('命令读取失败');
    expect(screen.getByText('会话读取失败')).toBeInTheDocument();
    expect(screen.queryByText('暂无下级 OPC')).not.toBeInTheDocument();
    expect(screen.queryByText('暂无在线 Session')).not.toBeInTheDocument();
    expect(screen.queryByText('暂无命令记录')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: '首次配置' })).not.toBeInTheDocument();
  });

  it('excludes acknowledged open alarms and disabled sources from attention issues and uses range=all on alarm links', async () => {
    const mount = setup();
    vi.mocked(api.overview).mockResolvedValue(
      normalizeOverview({
        manager_state: 'Running',
        total_sources: 1,
        connected_sources: 0,
        open_alarms: 1,
        unacknowledged_alarms: 0,
        data_quality: { good: 0, bad: 0, total: 0 },
      }),
    );
    vi.mocked(api.sources).mockResolvedValue([
      normalizeSource({
        id: 'disabled-src',
        group_id: 'line',
        enabled: false,
        connection_state: 'Disconnected',
        session_state: 'Inactive',
        subscription_state: 'Inactive',
        catalog_state: 'Discovering',
      }),
    ]);
    vi.mocked(api.alarms).mockResolvedValue({
      items: [
        {
          id: 1,
          sourceId: 'disabled-src',
          kind: 'source.connection',
          severity: 'Warning',
          state: 'Open',
          message: '已确认但未恢复的告警',
          occurrences: 1,
          acknowledgedAt: '2026-09-01T00:00:00Z',
          acknowledgedBy: 'admin',
          openedAt: '2026-08-30T00:00:00Z',
          updatedAt: '2026-08-30T00:00:00Z',
          revision: 2,
        },
      ],
      total: 1,
      page: 1,
      pageSize: 50,
    });
    mount();
    const attention = within(screen.getByLabelText('当前关注'));
    expect(await attention.findByText('当前无需人工处理')).toBeInTheDocument();
    expect(attention.queryByText(/未确认告警/)).not.toBeInTheDocument();
    expect(attention.queryByText(/来源异常/)).not.toBeInTheDocument();
    const strip = within(screen.getByLabelText('运行态势'));
    const unackMetric = strip.getByRole('link', { name: /未确认告警/ });
    expect(unackMetric).toHaveTextContent('0');
    expect(unackMetric).toHaveAttribute('href', '/operations?tab=alarms&state=Open&range=all');
    expect(strip.getByRole('link', { name: '查看告警' })).toHaveAttribute(
      'href',
      '/operations?tab=alarms&state=Open&range=all',
    );
  });
});

describe('unified shift dashboard merged capabilities', () => {
  it('surfaces /healthz degradation and certificate expiry warnings in strip and attention queue', async () => {
    const mount = setup();
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        if (String(input) === '/healthz') {
          return Promise.resolve(jsonResponse({ ok: false, checks: { database: 'ok', upstream_catalog: 'locked' } }, 503));
        }
        return Promise.resolve(jsonResponse({}));
      }),
    );
    vi.mocked(api.systemInfo).mockResolvedValue(
      normalizeSystemInfo({
        opc_endpoint: 'opc.tcp://10.0.0.10:4840',
        certificate: {
          subject: 'CN=RCD Manager',
          valid_now: true,
          days_remaining: 12,
          expiry_warning: true,
          not_after: '2026-12-31T00:00:00Z',
        },
        storage: {},
        metrics: {},
      }),
    );

    mount();
    const strip = within(screen.getByLabelText('运行态势'));
    expect(await strip.findByText('降级')).toBeInTheDocument();
    expect(strip.getByText('子系统检查异常')).toBeInTheDocument();

    const healthLink = await screen.findByRole('link', { name: /管理服务子系统检查异常/ });
    expect(healthLink).toHaveAttribute('href', '/settings?tab=runtime');
    const certLink = screen.getByRole('link', { name: /OPC UA 服务证书即将到期/ });
    expect(certLink).toHaveAttribute('href', '/settings?tab=runtime');
  });

  it('shows expired certificate warning directly in health strip when /healthz is healthy', async () => {
    const mount = setup();
    vi.mocked(api.systemInfo).mockResolvedValue(
      normalizeSystemInfo({
        certificate: {
          subject: 'CN=RCD Manager',
          valid_now: false,
          days_remaining: 0,
          expiry_warning: true,
          not_after: '2026-01-01T00:00:00Z',
        },
        storage: {},
        metrics: {},
      }),
    );

    mount();
    const strip = within(screen.getByLabelText('运行态势'));
    expect(await strip.findByText('证书已过期')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /OPC UA 服务证书已过期或尚未生效/ })).toHaveAttribute(
      'href',
      '/settings?tab=runtime',
    );
  });

  it('merges workbench group routing, auto-switch pills, full non-truncated sources, and contextual links', async () => {
    const mount = setup();
    vi.mocked(api.overview).mockResolvedValue(
      normalizeOverview({
        manager_state: 'Running',
        group_count: 2,
        source_count: 7,
        connected_sources: 5,
        abnormal_sources: 1,
        open_alarms: 1,
        unacknowledged_alarms: 1,
        session_count: 0,
        data_quality: { good: 120, bad: 5, total: 125 },
      }),
    );
    vi.mocked(api.groups).mockResolvedValue([
      normalizeGroup({
        id: 'fire',
        name: '一号机消防',
        default_source_id: 'rcd-1',
        revision: 3,
        source_count: 7,
        good_points: 120,
        bad_points: 5,
        total_points: 125,
        pending_commands: 0,
        status: 'Degraded',
      }),
      normalizeGroup({
        id: 'pump',
        name: '给水泵组',
        default_source_id: 'rcd-2',
        revision: 2,
        source_count: 1,
        good_points: 30,
        bad_points: 0,
        total_points: 30,
        pending_commands: 1,
        status: 'Healthy',
      }),
    ]);
    vi.mocked(redundancyApi.getRedundancy).mockImplementation(async (groupId) =>
      groupId === 'pump' ? defaultRedundancyView('pump', { enabled: true }) : defaultRedundancyView(groupId),
    );
    vi.mocked(api.sources).mockResolvedValue([
      normalizeSource({
        id: 'rcd-1',
        name: '主采集网关',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.21:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        available_group_ids: ['fire'],
        good_points: 25,
        bad_points: 5,
        total_points: 30,
        status_code_counts: { '0x80310000': 5 },
        revision: 2,
      }),
      normalizeSource({
        id: 'rcd-2',
        name: '备采集网关',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.22:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        available_group_ids: ['fire', 'pump'],
        good_points: 30,
        bad_points: 0,
        total_points: 30,
        revision: 1,
      }),
      normalizeSource({
        id: 'rcd-3',
        name: '三号网关',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.23:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        good_points: 20,
        bad_points: 0,
        total_points: 20,
        revision: 1,
      }),
      normalizeSource({
        id: 'rcd-4',
        name: '四号网关',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.24:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        good_points: 20,
        bad_points: 0,
        total_points: 20,
        revision: 1,
      }),
      normalizeSource({
        id: 'rcd-5',
        name: '五号网关',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.25:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        good_points: 15,
        bad_points: 0,
        total_points: 15,
        revision: 1,
      }),
      normalizeSource({
        id: 'rcd-6',
        name: '六号网关',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.26:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        good_points: 10,
        bad_points: 0,
        total_points: 10,
        revision: 1,
      }),
      normalizeSource({
        id: 'rcd-disabled',
        name: '停用测试源',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.10.1.99:4841/',
        enabled: false,
        connection_state: 'Disconnected',
        session_state: 'Inactive',
        subscription_state: 'Inactive',
        catalog_state: 'Discovering',
        revision: 1,
      }),
    ]);
    vi.mocked(api.alarms).mockResolvedValue({
      items: [
        {
          id: 7,
          sourceId: 'rcd-1',
          kind: 'source.point_quality',
          severity: 'Warning',
          state: 'Open',
          message: '下级点位质量异常（5/30 个点位异常）',
          occurrences: 1,
          openedAt: '2026-08-25T00:50:00Z',
          updatedAt: '2026-08-25T00:55:00Z',
          revision: 1,
        },
      ],
      total: 1,
      page: 1,
      pageSize: 50,
    });

    mount();

    // All 7 sources are rendered in the full source health table (no 5-row truncation)
    const sourcePanel = within(screen.getByLabelText('全部下级来源健康'));
    expect(await sourcePanel.findByText('主采集网关')).toBeInTheDocument();
    expect(sourcePanel.getByText('六号网关')).toBeInTheDocument();
    expect(sourcePanel.getByText('停用测试源')).toBeInTheDocument();
    expect(sourcePanel.getByTitle(/通信中断（BadNoCommunication · 0x80310000）：5 点/)).toBeInTheDocument();

    // Contextual jump links exist for source rows (运维 / 异常点 / 日志 / 通信)
    const opsLinks = sourcePanel.getAllByRole('link', { name: '运维' });
    expect(opsLinks.some((link) => link.getAttribute('href') === '/sources?operations=rcd-1')).toBe(true);
    const badPointLinks = sourcePanel.getAllByRole('link', { name: '异常点' });
    expect(
      badPointLinks.some((link) => link.getAttribute('href') === '/points?source=rcd-1&quality=bad'),
    ).toBe(true);
    expect(
      badPointLinks.every((link) => !link.getAttribute('href')?.includes('group=')),
    ).toBe(true);
    const logLinks = sourcePanel.getAllByRole('link', { name: '日志' });
    expect(logLinks.some((link) => link.getAttribute('href') === '/lower-logs?source=rcd-1')).toBe(true);
    const commLinks = sourcePanel.getAllByRole('link', { name: '通信' });
    expect(commLinks.some((link) => link.getAttribute('href') === '/communication?source=rcd-1')).toBe(true);

    // Auto-switch status capsules reflect default closed vs enabled
    expect(await screen.findByText('关闭')).toBeInTheDocument();
    expect(await screen.findByText('已开启')).toBeInTheDocument();

    // Disabled source is NOT listed as an attention issue; degraded badPoints & pending commands ARE listed with deep links
    const attention = within(screen.getByLabelText('当前关注'));
    expect(attention.getByRole('link', { name: /点位质量降级 · 主采集网关/ })).toHaveAttribute(
      'href',
      '/points?source=rcd-1&quality=bad',
    );
    expect(attention.getByRole('link', { name: /执行中命令 · 给水泵组/ })).toHaveAttribute(
      'href',
      '/commands?group=pump',
    );
    const strip = within(screen.getByLabelText('运行态势'));
    expect(strip.getByRole('link', { name: /1.*执行中/ })).toHaveAttribute('href', '/commands');
    const pumpRow = screen.getByRole('row', { name: /给水泵组/ });
    expect(within(pumpRow).getByRole('link', { name: '1' })).toHaveAttribute('href', '/commands?group=pump');
    expect(attention.getByRole('link', { name: /未确认告警 · 主采集网关/ })).toHaveAttribute(
      'href',
      '/operations?tab=alarms&state=Open&range=all&source=rcd-1',
    );
    expect(attention.queryByText(/停用测试源/)).not.toBeInTheDocument();

    // 设置默认源 is enabled for fire even with 0 sessions and opens SourceSwitchDialog
    const switchButtons = screen.getAllByRole('button', { name: '设置默认源' });
    expect(switchButtons[0]).toBeEnabled();
    expect(switchButtons[1]).toBeDisabled(); // pump has pendingCommandCount = 1
    const user = userEvent.setup();
    await user.click(switchButtons[0]);
    expect(await screen.findByRole('dialog')).toHaveTextContent('设置逻辑组默认数据源');
  });

  it('shows attached/detached sessions, empty-string route divergence, conflict sources, calc/version/command deep links', async () => {
    const mount = setup();
    vi.mocked(api.overview).mockResolvedValue(
      normalizeOverview({
        manager_state: 'Running',
        group_count: 1,
        source_count: 2,
        connected_sources: 2,
        session_count: 2,
        data_quality: { good: 30, bad: 0, total: 30 },
      }),
    );
    vi.mocked(api.groups).mockResolvedValue([
      normalizeGroup({
        id: 'fire',
        name: '消防组',
        default_source_id: 'rcd-1',
        revision: 2,
        source_count: 2,
        status: 'Healthy',
      }),
    ]);
    vi.mocked(api.sources).mockResolvedValue([
      normalizeSource({
        id: 'rcd-1',
        name: '冲突源',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.0.0.1:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'CatalogConflict',
        catalog_conflicts: [
          { kind: 'variable', group_id: 'fire', identifier: 'KKS1', source_ids: ['rcd-1', 'rcd-2'], message: '类型冲突' },
        ],
        revision: 1,
      }),
      normalizeSource({
        id: 'rcd-2',
        name: '备源',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.0.0.2:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        available_group_ids: ['fire'],
        revision: 1,
      }),
    ]);
    vi.mocked(api.sessions).mockResolvedValue([
      normalizeSession({
        id: 'sess-detached-1',
        client_name: '中控 SCADA-A',
        remote_address: '10.10.2.50:55123',
        attached: false,
        subscription_count: 2,
        monitored_item_count: 64,
        routes: { fire: { group_id: 'fire', source_id: 'rcd-2', revision: 5 } },
      }),
      normalizeSession({
        id: 'sess-empty',
        client_name: '未选源客户端',
        remote_address: '10.10.2.51:1234',
        attached: true,
        subscription_count: 1,
        monitored_item_count: 0,
        routes: { fire: { group_id: 'fire', source_id: '', revision: 2 } },
      }),
    ]);
    vi.mocked(api.commands).mockResolvedValue({
      items: [
        {
          id: 'cmd-1',
          createdAt: '2026-09-01T00:00:00Z',
          groupId: 'fire',
          sourceId: 'rcd-1',
          port: '/dev/ttyS0',
          operation: 'Write',
          result: 'Failed',
          error: 'ack_timeout',
          durationMs: 5000,
        },
      ],
      total: 1,
      page: 1,
      pageSize: 10,
    });
    vi.mocked(calculationApi.status).mockResolvedValue({ ...calculationStatus, ruleCount: 10, goodCount: 8, badCount: 2 });
    vi.mocked(api.deviceVersions).mockResolvedValue(
      normalizeDeviceVersionPage({
        items: [],
        total: 3,
        summary: { total: 3, domestic: 2, legacy_russian: 0, unknown: 1, mismatch: 0, failed: 1, offline_cached: 0 },
      }),
    );

    mount();

    const sessionPanel = within(screen.getByLabelText('在线上级 Session'));
    expect(await sessionPanel.findByText('中控 SCADA-A')).toBeInTheDocument();
    expect(sessionPanel.getByText('已断开（会话保留）')).toBeInTheDocument();
    expect(sessionPanel.getByText('连接正常')).toBeInTheDocument();
    expect(sessionPanel.getAllByText(/偏离默认源/)).toHaveLength(2);

    // Attention queue deep links for conflict, failed command, deviation, calculation bad, and version failure
    const attention = within(screen.getByLabelText('当前关注'));
    expect(attention.getByRole('link', { name: /目录冲突 · 冲突源/ })).toHaveAttribute('href', '/sources?operations=rcd-1');
    expect(attention.getByRole('link', { name: /近期命令执行异常/ })).toHaveAttribute(
      'href',
      '/commands?status=Failed&source=rcd-1',
    );
    expect(attention.getByRole('link', { name: /Session 路由偏离默认/ })).toHaveAttribute('href', '/groups');
    expect(attention.getByRole('link', { name: /计算结果质量异常/ })).toHaveAttribute('href', '/calculations?quality=bad');
    expect(attention.getByRole('link', { name: /设备版本需要检查/ })).toHaveAttribute(
      'href',
      '/device-versions?status=failed',
    );

    // No duplicated 点表点表冲突 / 目录目录冲突
    expect(screen.queryByText(/点表点表冲突|目录目录冲突/)).not.toBeInTheDocument();

    // Quick session switch opens SourceSwitchDialog targeting the session
    const user = userEvent.setup();
    await user.click(sessionPanel.getAllByRole('button', { name: '切源' })[0]);
    await waitFor(() => {
      const dialog = screen.getByRole('dialog');
      expect(dialog).toHaveTextContent('目标上级 Session');
    });
  });

  it('wires React Router callbacks and inline edit modal into SourceDiagnosticsModal without raw hash links', async () => {
    const mount = setup();
    vi.mocked(api.groups).mockResolvedValue([
      normalizeGroup({
        id: 'fire',
        name: '消防组',
        default_source_id: 'rcd-1',
        revision: 2,
        source_count: 1,
        status: 'Degraded',
      }),
    ]);
    vi.mocked(api.sources).mockResolvedValue([
      normalizeSource({
        id: 'rcd-1',
        name: '冲突源',
        group_id: 'fire',
        endpoint: 'opc.tcp://10.0.0.1:4841/',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'CatalogConflict',
        catalog_conflicts: [
          { kind: 'variable', group_id: 'fire', identifier: 'KKS1', source_ids: ['rcd-1', 'rcd-2'], message: '类型冲突' },
        ],
        revision: 1,
      }),
    ]);

    mount();
    const user = userEvent.setup();
    const sourcePanel = within(screen.getByLabelText('全部下级来源健康'));
    await user.click(await sourcePanel.findByRole('button', { name: '冲突' }));

    const diagDialog = screen.getByRole('dialog', { name: /点位目录冲突 · rcd-1/ });
    expect(diagDialog.querySelectorAll('a[href^="#/"]')).toHaveLength(0);
    expect(within(diagDialog).getByRole('button', { name: '打开下级运维' })).toBeInTheDocument();
    expect(within(diagDialog).getByRole('button', { name: '查看下级日志' })).toBeInTheDocument();

    // Editing opens SourceFormModal for this source directly.
    await user.click(within(diagDialog).getByRole('button', { name: '编辑连接' }));
    const editDialog = await screen.findByRole('dialog');
    expect(within(editDialog).getByDisplayValue('rcd-1')).toBeInTheDocument();
    await user.click(within(editDialog).getByRole('button', { name: '取消' }));

    // Opening operations navigates through React Router.
    await user.click(sourcePanel.getByRole('button', { name: '冲突' }));
    await user.click(within(screen.getByRole('dialog', { name: /点位目录冲突 · rcd-1/ })).getByRole('button', { name: '打开下级运维' }));
    expect(screen.getByTestId('router-location')).toHaveTextContent('/sources?operations=rcd-1');

    // Viewing logs navigates through React Router.
    await user.click(sourcePanel.getByRole('button', { name: '冲突' }));
    await user.click(within(screen.getByRole('dialog', { name: /点位目录冲突 · rcd-1/ })).getByRole('button', { name: '查看下级日志' }));
    expect(screen.getByTestId('router-location')).toHaveTextContent('/lower-logs?source=rcd-1');
  });

  it('exposes PageHeader code without altering heading name, applies HealthStrip data-tone, and shows 4-state source summary', async () => {
    const mount = setup();
    vi.mocked(api.overview).mockResolvedValue(
      normalizeOverview({
        manager_state: 'Running',
        group_count: 1,
        source_count: 4,
        connected_sources: 2,
        abnormal_sources: 1,
        open_alarms: 2,
        unacknowledged_alarms: 1,
        data_quality: { good: 40, bad: 3, total: 43 },
      }),
    );
    vi.mocked(api.sources).mockResolvedValue([
      normalizeSource({
        id: 'src-ok',
        name: '正常源',
        group_id: 'g1',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        good_points: 20,
        bad_points: 0,
        total_points: 20,
      }),
      normalizeSource({
        id: 'src-deg',
        name: '降级源',
        group_id: 'g1',
        enabled: true,
        connection_state: 'Connected',
        session_state: 'Active',
        subscription_state: 'Active',
        catalog_state: 'Ready',
        good_points: 20,
        bad_points: 3,
        total_points: 23,
      }),
      normalizeSource({
        id: 'src-bad',
        name: '断线源',
        group_id: 'g1',
        enabled: true,
        connection_state: 'Disconnected',
        session_state: 'Inactive',
        subscription_state: 'Inactive',
        catalog_state: 'Ready',
      }),
      normalizeSource({
        id: 'src-off',
        name: '停用源',
        group_id: 'g1',
        enabled: false,
        connection_state: 'Disconnected',
        session_state: 'Inactive',
        subscription_state: 'Inactive',
        catalog_state: 'Ready',
      }),
    ]);

    mount();

    expect(screen.getByRole('heading', { level: 1, name: '运行总览' })).toBeInTheDocument();
    expect(document.querySelector('.page-code')).toHaveTextContent('OVERVIEW');

    const strip = within(screen.getByLabelText('运行态势'));
    await waitFor(() => {
      expect(strip.getByRole('link', { name: /下级来源/ })).toHaveAttribute('data-tone', 'bad');
    });
    expect(strip.getByRole('link', { name: /未确认告警/ })).toHaveAttribute('data-tone', 'bad');
    expect(strip.getByRole('link', { name: '查看告警' })).toHaveClass('button-danger');

    const sourcePanel = within(screen.getByLabelText('全部下级来源健康'));
    expect(await sourcePanel.findByText('正常 1 · 异常 1 · 降级 1 · 停用 1')).toBeInTheDocument();
    const degRow = within(sourcePanel.getByRole('row', { name: /降级源/ }));
    const degBadPointsLink = degRow.getByRole('link', { name: '异常点' });
    expect(degBadPointsLink).toHaveClass('button-danger-outline');
    expect(degBadPointsLink).toHaveAttribute('href', '/points?source=src-deg&quality=bad');
  });

  it('sets warning data-tone across unconfirmed HealthStrip metrics and calm button when zero alarms', async () => {
    const mount = setup();
    vi.mocked(api.overview).mockRejectedValue(new Error('概览不可用'));
    mount();

    const strip = within(screen.getByLabelText('运行态势'));
    await waitFor(() => expect(strip.getByText('状态未知')).toBeInTheDocument());
    expect(strip.getByRole('link', { name: /管理 OPC \/ 证书/ })).toHaveAttribute('data-tone', 'warning');
    expect(strip.getByRole('link', { name: /下级来源/ })).toHaveAttribute('data-tone', 'warning');
    expect(strip.getByRole('link', { name: /上位机会话/ })).toHaveAttribute('data-tone', 'warning');
    expect(strip.getByRole('link', { name: /未确认告警/ })).toHaveAttribute('data-tone', 'warning');
    expect(strip.getByRole('link', { name: '查看告警' })).toHaveClass('button-secondary');
  });
});
