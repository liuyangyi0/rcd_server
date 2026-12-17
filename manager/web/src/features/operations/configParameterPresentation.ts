import type { ConfigField } from '../../api/operations';

const descriptions: Record<string, [string, string]> = {
  'logging.http_push.queue_capacity': ['日志内存队列容量（条）', '等待上传的日志条数上限。'],
  'logging.http_push.spool_directory': ['日志补传缓存目录', '下级本机的缓存目录，不是管理端或浏览器的路径。'],
  'logging.http_push.spool_max_bytes': ['日志补传缓存上限（字节）', '下级磁盘缓存容量，例如 16777216 为 16 MiB。'],
  'logging.http_push.request_timeout_ms': ['日志上传请求超时（ms）', '一次 HTTP 日志上传允许等待的时间。'],
  'logging.http_push.batch_size': ['每批日志条数', '每次上传最多包含的日志条数。'],
  'logging.http_push.flush_interval_ms': ['日志上传间隔（ms）', '正常情况下合并上传日志的间隔。'],
  'logging.http_push.enabled': ['启用日志推送', '将下级日志发送到已配置的管理端。'],
  'logging.http_push.url': ['日志接收地址', '管理端日志接收接口地址。'],
  'logging.http_push.source_id': ['日志来源标识', '应与管理端已登记的物理来源一致。'],
};
const common = new Set(['command_retry_count', 'command_interval_ms', 'query_retry_count', 'timeout',
  'poll_interval_ms', 'parity_switch_delay_ms', 'transmit_settle_guard_ms', 'send_interval_ms', 'first_byte_gap_ms',
  'input_refresh_interval_ms', 'receive_timeout_ms', 'snapshot_max_age_ms', 'transmit_enabled', 'send_on_change',
  'missing_input_policy', 'input_expiry_enabled', 'communication_role', 'device', 'baud_rate', 'data_bits', 'parity', 'stop_bits']);

export function parameterPresentation(field: ConfigField) {
  const control = communicationSwitchKind(field);
  if (control) {
    const labels = { port: '串口总开关', receive: '接收数据', transmit: '发送数据' };
    const hints = {
      port: '控制是否打开物理串口。关闭后，接收和发送都不运行；打开后分别按下面两个开关执行。',
      receive: '控制接收并解析对方报文。需要串口总开关开启；接收与发送可以同时启用。',
      transmit: '控制向对方发送数据。需要串口总开关开启，并满足输入和串口避让条件；不代表已经发送成功。',
    };
    return { label: labels[control], hint: hints[control], group: '通信角色与启停', common: true };
  }
  if (field.key === 'communication_role') return { label: '本方通信角色', hint: field.hint || '切换角色后请核对新点表和三个开关，保存并重启生效。', group: '通信角色与启停', common: true };
  const known = descriptions[field.key];
  const leaf = String(field.path.at(-1) ?? field.key);
  const group = field.key.startsWith('logging.') ? '日志' : field.key.startsWith('calculation.') ? '计算'
    : /command_(?:retry_count|interval_ms)$/.test(leaf) ? '控制命令'
    : field.path.includes('synchronization') ? '同步发送'
    : field.key.startsWith('settings.') ? '采集轮询'
    : field.key.startsWith('serial.') || field.key.startsWith('ports.') ? '串口与通信' : '其它设置';
  return {
    label: field.label === field.key && known ? known[0] : field.label,
    hint: field.label === field.key && known ? known[1] : field.hint,
    group, common: common.has(leaf),
  };
}

// Match domain paths, not just "enabled": logging and acquisition switches
// must keep their own meaning. Field keys use display indices; paths are zero based.
export function communicationSwitchKind(field: ConfigField): 'port' | 'receive' | 'transmit' | undefined {
  const p = field.path;
  if (p[0] !== 'ports' || typeof p[1] !== 'number') return undefined;
  if (p.length === 3 && p[2] === 'enabled') return 'port';
  if (p.length === 5 && p[2] === 'tasks' && typeof p[3] === 'number' && p[4] === 'enabled') return 'receive';
  if (p.length === 4 && p[2] === 'synchronization' && p[3] === 'transmit_enabled') return 'transmit';
  return undefined;
}

export function parameterOption(field: ConfigField, value: string | number | boolean) {
  if (field.path.at(-1) === 'parity') return ({ none: 'N / None（无校验）', odd: 'O / Odd（奇校验）', even: 'E / Even（偶校验）', mark: 'M / Mark（固定1）', space: 'S / Space（固定0）' } as Record<string,string>)[String(value).toLowerCase()] ?? String(value);
  if (field.key === 'communication_role') return ({unit1:'1号侧（接收9→1，发送1→9）',unit9:'9号侧（接收1→9，发送9→1）',unit2:'2号侧（接收9→2）'} as Record<string,string>)[String(value)] ?? String(value);
  if (field.path.includes('synchronization')) {
    const leaf = field.path.at(-1);
    if (leaf === 'send_on_change') return value === true ? '值变化后尽快发送，并保留周期发送' : '仅按周期发送';
    if (leaf === 'input_expiry_enabled') return value === true ? '检查有效期' : '不检查有效期';
    if (leaf === 'missing_input_policy') return ({ require_complete: '必须齐全，否则暂停发送', fill_normal: '按发送方向补齐默认数据' } as Record<string, string>)[String(value)] ?? String(value);
  }
  if (typeof value === 'boolean') return value ? '启用' : '停用';
  if (field.key === 'calculation.mode') return value === 'local' ? '下级计算（local）' : value === 'manager' ? '管理端计算（manager）' : String(value);
  return String(value);
}

/** Match by the complete owning table so multiple serial ports stay independent. */
export function parameterInactiveReason(field: ConfigField, fields: ConfigField[], edits: Record<string, string>) {
  if (field.path.at(-1) !== 'snapshot_max_age_ms' || !field.path.includes('synchronization')) return '';
  const owner = field.path.slice(0, -1);
  const enabled = fields.find((candidate) => candidate.path.at(-1) === 'input_expiry_enabled'
    && candidate.path.length === field.path.length
    && owner.every((part, index) => candidate.path[index] === part));
  if (enabled && (edits[enabled.key] ?? String(enabled.value)) === 'false') return '已关闭输入有效期检查，此数值暂不生效。';
  return '';
}
