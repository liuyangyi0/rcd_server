import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { operationsApi } from '../api/operations';
import { communicationApi, type CommunicationStatus } from '../api/communication';
import CommunicationPage from './CommunicationPage';

const state=vi.hoisted(()=>({sources:[{id:'wire-a',name:'测试通信来源',revision:7,enabled:true,connectionState:'Connected'}],hasSourcesSnapshot:true,sourcesError:null as Error|null}));
vi.mock('../api/queries',()=>({useSources:()=>({data:state.hasSourcesSnapshot?state.sources:undefined,dataUpdatedAt:Date.parse('2026-10-30T02:00:00Z'),isPending:false,isError:Boolean(state.sourcesError),error:state.sourcesError,refetch:vi.fn()})}));
let client:QueryClient;
let rerenderPage:()=>void;
const wire='3200640028007801e364606a650082a52002ccc205188112227c5c8c5cad0c6c0cd808c60e0676ac120042d807b62e03491b';
function status(id='wire-a',revision=7):CommunicationStatus {
 return {source_id:id,source_revision:revision,schema_version:1,instance_id:'fixture-only',software_version:'test',generation:id+'-boot',captured_at:'2026-10-30T02:00:00Z',ports:[{
 port_id:'sync',device:'/dev/not-a-real-port',enabled:false,baud_rate:28800,data_bits:8,parity:'space',stop_bits:1,tasks:[{id:'rx',enabled:false,protocol:'unit1-to9-v1'}],receive_state:'Disabled',last_error:'',reconnects:0,rejected_frames:0,discarded_bytes:0,partial_timeouts:0,traffic:{received_bytes:50,completed_transmit_bytes:0,decoded_frames:0,decode_errors:1},
 transmit:{transmit_enabled:false,transmit_state:'idle',send_ready:false,send_wait_reason:'port_disabled',change_pending:false,required_inputs:74,received_inputs:0,missing_inputs:74,stale_inputs:0,filled_inputs:0,complete_writes:0,last_send_error:'',tx_result_unknown:false,send_on_change:false,missing_input_policy:'fill_normal',input_expiry_enabled:true}}]};
}
function setup(entry='/communication?source=wire-a'){
 client=new QueryClient({defaultOptions:{queries:{retry:false},mutations:{retry:false}}});
 const page=()=> <QueryClientProvider client={client}><MemoryRouter initialEntries={[entry]}><CommunicationPage /></MemoryRouter></QueryClientProvider>;
 const view=render(page());rerenderPage=()=>view.rerender(page());return userEvent.setup();
}
beforeEach(()=>{
 state.sources=[{id:'wire-a',name:'测试通信来源',revision:7,enabled:true,connectionState:'Connected'}];
 state.hasSourcesSnapshot=true;state.sourcesError=null;
 vi.spyOn(operationsApi,'capabilities').mockImplementation(async(id,_s,revision)=>({source_id:id,source_revision:revision??7,supported:true,schema_version:1,features:['communication_profiles','communication_diagnostics'],max_config_bytes:0,max_log_bytes:0,configuration_apply:'restart'}));
 vi.spyOn(communicationApi,'status').mockImplementation(async(t)=>status(t.id,t.revision));
 vi.spyOn(communicationApi,'points').mockImplementation(async(t,f)=>({source_id:t.id,source_revision:t.revision,total:300,offset:f.offset,limit:f.limit,captured_at:'2026-10-30T02:00:00Z',items:[{name:'DATA.Buildings.91UBH.Fire',node_id:'ns=2;s=DATA.Buildings.91UBH.Fire',description:'楼宇 Fire 首字节（0–255）',direction:f.direction==='tx'?'tx':'rx',data_type:'UInt32',writable:f.direction==='tx',value:0,quality:'OutOfService',error:''}]}));
 vi.spyOn(communicationApi,'frames').mockImplementation(async(t,f)=>({source_id:t.id,source_revision:t.revision,total:128,offset:f.offset,limit:f.limit,captured_at:'2026-10-30T02:00:00Z',generation:f.generation??t.id+'-boot',snapshot_sequence:'1234567890123',capacity:128,evicted:12,items:[{id:'25',port_id:f.port_id,direction:'rx',state:'decode_error',observed_at:'2026-10-30T02:00:00Z',wire_length:50,wire_hex:wire,payload_length:100,payload_hex:'0900',truncated:false,error:'expected 1156 payload bytes, got 100'}]}));
});
afterEach(()=>{cleanup();client?.clear();vi.restoreAllMocks();});
describe('physical serial communication diagnostics',()=>{
 it.each([
  ['idle', false, false, 'transmission_disabled', '发送已停用'],
  ['uncertain', true, false, 'tx_result_unknown', '已停止自动发送'],
  ['idle', true, false, 'maintenance', '维护中，暂停写入及发送'],
  ['not_sent', true, true, '', '未开始写入'],
  ['idle', true, false, 'missing_inputs', '输入尚未齐全'],
  ['idle', true, true, '', '等待发送周期和串口空闲'],
 ] as const)('describes the observed TX status with expiry off (%s %s %s %s)', async(stage, enabled, ready, reason, message)=>{
  const data=status();
  const port=data.ports[0];
  port.enabled=true;
  port.receive_state='Open';
  Object.assign(port.transmit!,{missing_input_policy:reason==='missing_inputs'?'require_complete':'fill_normal',input_expiry_enabled:false,transmit_enabled:enabled,transmit_state:stage,send_ready:ready,send_wait_reason:reason,tx_result_unknown:stage==='uncertain'});
  vi.mocked(communicationApi.status).mockResolvedValue(data);
  const user=setup();
  await screen.findByText('当前运行配置');
  expect(screen.getByText('业务接收已停用')).toBeVisible();
  if(reason==='missing_inputs') {
    expect(screen.getByText(/必须写齐全部输入/)).toBeVisible();
    expect(screen.queryByText(/本次默认补齐|历史样本/)).toBeNull();
  }
  await user.click(screen.getByRole('tab',{name:'发送输入'}));
  const note=await screen.findByText(/已写入值不过期/);
  expect(note).toHaveTextContent(message);
  expect(note).not.toHaveTextContent('持续发送');
  if (!ready && reason !== 'missing_inputs') {
    expect(note).toHaveTextContent('尚未就绪');
    expect(note).not.toHaveTextContent('补齐0 项');
  }
  if(reason==='missing_inputs') {
    expect(note).toHaveTextContent('必须写齐全部输入');
    expect(note).not.toHaveTextContent('补齐');
  }
 });
 it('groups source, port and refresh controls and presents runtime values as named diagnostic sections',async()=>{
  setup();await screen.findByText('当前运行配置');
  const controls=screen.getByRole('region',{name:'通信查看控制'});
  expect(within(controls).getByRole('combobox',{name:'通信来源'})).toBeVisible();
  expect(within(controls).getByRole('combobox',{name:'物理串口'})).toBeVisible();
  expect(within(controls).getByRole('checkbox',{name:'自动刷新（2秒）'})).toBeVisible();
  expect(within(controls).getByRole('button',{name:'刷新状态'})).toBeVisible();
  const overview=screen.getByRole('region',{name:'通信运行概览'});
  const configuration=within(overview).getByRole('region',{name:'当前运行配置'});
  expect(configuration.querySelector('dl[aria-label="串口运行参数"]')).not.toBeNull();
  expect(within(configuration).getByText('S 固定0').closest('dd')).not.toBeNull();
  expect(within(configuration).getByText('test')).toBeVisible();
  expect(within(overview).getByRole('region',{name:'接收状态'})).toBeVisible();
  expect(within(overview).getByRole('region',{name:'发送状态'})).toBeVisible();
  expect(within(overview).getByRole('region',{name:'错误与异常'})).toBeVisible();
 });

 it('keeps frame actions, wire bytes and decoded payload in separately named blocks',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await user.click(await screen.findByRole('button',{name:'查看报文'}));
  const details=screen.getByRole('region',{name:'报文 #25 详情'});
  const actions=within(details).getByRole('group',{name:'报文操作'});
  expect(within(actions).getByRole('button',{name:'下载报文'})).toBeVisible();
  expect(within(actions).getByRole('button',{name:'复制原始报文'})).toBeVisible();
  expect(within(actions).getByRole('button',{name:'收起详情'})).toBeVisible();
  expect(within(details).getByRole('region',{name:'线上原始字节（HEX）'}).querySelector('pre')).toHaveTextContent(wire);
  expect(within(details).getByRole('region',{name:'解压载荷（HEX）'}).querySelector('pre')).toHaveTextContent('0900');
 });

 it('distinguishes disabled serial and valid OPC connection, and shows point types/access/quality',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  expect(screen.getByText(/S 固定0/)).toBeVisible();expect(screen.getByText('串口开关：停用',{exact:false})).toBeVisible();
  await user.click(screen.getByRole('tab',{name:'接收点位'}));
  expect(await screen.findByText('ns=2;s=DATA.Buildings.91UBH.Fire')).toBeVisible();
  expect(screen.getByText('只读接收')).toBeVisible();expect(screen.getByText('UInt32')).toBeVisible();
  await user.click(screen.getByRole('tab',{name:'发送输入'}));
  expect(await screen.findByRole('row',{name:/DATA_Buildings_91UBH_Fire/})).toHaveTextContent('发送已停用');
  expect(screen.getByText(/默认补齐项/)).toBeVisible();
  expect(screen.queryByRole('button',{name:'发送命令'})).not.toBeInTheDocument();
 });
 it('keeps raw bytes separate from decoded payload, caps frame pages and pins pagination',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'接收点位'}));await screen.findByText('只读接收');
  await user.selectOptions(screen.getByRole('combobox',{name:'每页条数'}),'200');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await screen.findByText('CRC通过，业务解析失败');
  const lastFramesCall = () => {
    const calls = vi.mocked(communicationApi.frames).mock.calls;
    return calls[calls.length - 1];
  };
  expect(lastFramesCall()?.[1].limit).toBe(50);
  expect(screen.getByText(/已滚动移除12条/)).toBeVisible();
  await user.click(screen.getByRole('button',{name:'查看报文'}));
  expect(screen.getByText(wire)).toBeVisible();expect(screen.getByText('0900')).toBeVisible();
  expect(screen.queryByRole('button',{name:'重发'})).not.toBeInTheDocument();
  await user.click(screen.getByRole('button',{name:'下一页'}));
  await waitFor(()=>expect(lastFramesCall()?.[1]).toMatchObject({offset:50,generation:'wire-a-boot',before_sequence:'1234567890123'}));
 });
 it('preserves a timestamped stale snapshot and exposes refresh errors',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  vi.mocked(communicationApi.status).mockRejectedValue(new Error('来源已离线'));
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await screen.findByText(/已有数据是上次成功快照/);
  expect(screen.getByText('当前运行配置')).toBeVisible();expect(screen.getByText('来源已离线')).toBeVisible();
 });

 it('keeps the selected frame tab, page and details when a background source-list refresh fails',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await user.click(await screen.findByRole('button',{name:'查看报文'}));
  await user.click(screen.getByRole('button',{name:'下一页'}));
  await screen.findByText('2 / 6 页');
  const details=screen.getByRole('region',{name:'报文 #25 详情'});
  act(()=>{state.sourcesError=new Error('来源列表后台刷新超时');rerenderPage();});
  expect(screen.getByRole('tab',{name:'原始收发报文'})).toHaveAttribute('aria-selected','true');
  expect(screen.getByText('2 / 6 页')).toBeVisible();
  expect(screen.getByRole('region',{name:'报文 #25 详情'})).toBe(details);
  expect(within(details).getByText(wire)).toBeVisible();
  expect(screen.getByText(/来源列表刷新失败，继续使用上次成功的来源列表/)).toBeVisible();
  expect(screen.getByText('来源列表后台刷新超时')).toBeVisible();
  expect(screen.getByRole('button',{name:'重试来源列表'})).toBeVisible();
  expect(screen.getByText(/已有数据是上次成功快照/)).toBeVisible();
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(screen.getByRole('combobox',{name:'通信来源'})).toHaveValue('wire-a');
  const frameCalls = vi.mocked(communicationApi.frames).mock.calls;
  expect(frameCalls[frameCalls.length - 1]?.[0]).toEqual({id:'wire-a',revision:7});
  act(()=>{state.sourcesError=null;rerenderPage();});
  expect(screen.getByRole('region',{name:'报文 #25 详情'})).toBe(details);
  expect(screen.queryByText(/来源列表刷新失败/)).not.toBeInTheDocument();
  expect(screen.queryByText(/已有数据是上次成功快照/)).not.toBeInTheDocument();
 });

 it('shows a full source-list error only when no successful list has been read',async()=>{
  state.hasSourcesSnapshot=false;state.sourcesError=new Error('来源列表首次读取失败');
  setup();
  expect(screen.getByRole('alert')).toHaveTextContent('来源列表首次读取失败');
  expect(screen.queryByText(/继续使用上次成功的来源列表/)).not.toBeInTheDocument();
  expect(screen.queryByText('正在加载…')).not.toBeInTheDocument();
  expect(communicationApi.status).not.toHaveBeenCalled();
 });
 it('does not invoke missing diagnostics on an older communication program',async()=>{
  vi.mocked(operationsApi.capabilities).mockResolvedValue({source_id:'wire-a',source_revision:7,supported:true,schema_version:1,features:['communication_profiles'],max_config_bytes:0,max_log_bytes:0,configuration_apply:'restart'});
  setup();await screen.findByText('该来源尚未提供通信诊断');expect(communicationApi.status).not.toHaveBeenCalled();
 });

 it('discovers a diagnostics-only source without requiring configuration profiles',async()=>{
  vi.mocked(operationsApi.capabilities).mockResolvedValue({source_id:'wire-a',source_revision:7,supported:true,schema_version:1,features:['communication_diagnostics'],max_config_bytes:0,max_log_bytes:0,configuration_apply:'restart'});
  setup('/communication');
  await screen.findByText('当前运行配置');
  expect(screen.getByRole('combobox',{name:'通信来源'})).toHaveValue('wire-a');
 });

 it('shows capability lookup failure instead of claiming that no source exists',async()=>{
  vi.mocked(operationsApi.capabilities).mockRejectedValueOnce(new Error('能力读取超时'));
  const user=setup('/communication');
  await screen.findByText('无法确认通信来源能力');
  expect(screen.getByText('能力读取超时')).toBeVisible();
  expect(screen.queryByText('没有可用的通信来源')).not.toBeInTheDocument();
  expect(communicationApi.status).not.toHaveBeenCalled();
  await user.click(screen.getByRole('button',{name:'重试'}));
  await screen.findByText('当前运行配置');
 });

 it('identifies a deleted URL source and offers a valid replacement',async()=>{
  const user=setup('/communication?source=deleted');
  await screen.findByText('指定的通信来源不存在');
  await user.click(await screen.findByRole('button',{name:'选择可用通信来源'}));
  await screen.findByText('当前运行配置');
  expect(screen.getByRole('combobox',{name:'通信来源'})).toHaveValue('wire-a');
 });

 it('ends initial status loading on failure without inventing an earlier snapshot',async()=>{
  vi.mocked(communicationApi.status).mockRejectedValue(new Error('状态读取超时'));
  setup();
  await screen.findByText('状态读取超时');
  expect(screen.queryByText('正在加载…')).not.toBeInTheDocument();
  expect(screen.queryByText(/已有数据是上次成功快照/)).not.toBeInTheDocument();
  expect(screen.getByText(/尚未取得状态快照/)).toBeVisible();
 });

 it.each([
  ['接收点位','points','没有匹配的点位'],
  ['发送输入','points','没有匹配的点位'],
  ['原始收发报文','frames','还没有收发报文'],
 ] as const)('does not present failed initial %s reads as empty data',async(tab,endpoint,emptyTitle)=>{
  vi.mocked(communicationApi[endpoint]).mockRejectedValue(new Error('诊断读取失败'));
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:tab}));
  await screen.findByText('诊断读取失败');
  expect(screen.queryByText(emptyTitle)).not.toBeInTheDocument();
  expect(screen.queryByText('正在加载…')).not.toBeInTheDocument();
  expect(screen.queryByRole('button',{name:'下一页'})).not.toBeInTheDocument();
 });

 it('refreshes the current pinned frame page and provides an explicit return to live data',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await screen.findByText('CRC通过，业务解析失败');
  await user.click(screen.getByRole('button',{name:'下一页'}));
  const lastFrameCall = () => {
    const calls = vi.mocked(communicationApi.frames).mock.calls;
    return calls[calls.length - 1];
  };
  await waitFor(()=>expect(lastFrameCall()?.[1]).toMatchObject({offset:25,generation:'wire-a-boot',before_sequence:'1234567890123'}));
  const count=vi.mocked(communicationApi.frames).mock.calls.length;
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await waitFor(()=>expect(vi.mocked(communicationApi.frames).mock.calls.length).toBeGreaterThan(count));
  expect(lastFrameCall()?.[1]).toMatchObject({offset:25,before_sequence:'1234567890123'});
  expect(screen.getByText('2 / 6 页')).toBeVisible();
  expect(screen.getByText(/固定编号上限 #1234567890123/)).toBeVisible();
  await user.click(screen.getByRole('button',{name:'返回最新报文'}));
  await waitFor(()=>expect(lastFrameCall()?.[1]).toMatchObject({offset:0,before_sequence:undefined,generation:'wire-a-boot'}));
  expect(screen.queryByRole('button',{name:'返回最新报文'})).not.toBeInTheDocument();
 });

 it('updates an opened TX frame as its stage completes',async()=>{
  const original=vi.mocked(communicationApi.frames).getMockImplementation()!;
  let phase='writing';
  vi.mocked(communicationApi.frames).mockImplementation(async(t,f,s)=>{
   const page=await original(t,f,s);
   return {...page,items:page.items.map((frame)=>({...frame,direction:'tx' as const,state:phase,error:'',finished_at:phase==='complete'?'2026-10-30T02:00:01Z':undefined}))};
  });
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await user.click(await screen.findByRole('button',{name:'查看报文'}));
  const details=screen.getByRole('region',{name:'报文 #25 详情'});
  expect(within(details).getByRole('heading',{name:'#25 · 正在提交给驱动'})).toBeVisible();
  phase='complete';
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await within(details).findByRole('heading',{name:'#25 · 完整写出完成'});
  expect(within(details).queryByRole('heading',{name:'#25 · 正在提交给驱动'})).not.toBeInTheDocument();
  expect(within(details).getByText(/结束时间/)).toBeVisible();
 });

 it('keeps cached point rows visible on refresh failure with a compact retry notice',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'接收点位'}));
  await screen.findByText('只读接收');
  vi.mocked(communicationApi.points).mockRejectedValue(new Error('点位刷新超时'));
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await screen.findByText('点位刷新超时');
  expect(screen.getByText('只读接收')).toBeVisible();
  expect(screen.getByText(/点位刷新失败，下面保留上次快照/)).toBeVisible();
  expect(screen.getByRole('button',{name:'重试点位'})).toBeVisible();
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
 });

 it('rereads points after a late status response reveals a process restart while polling is paused',async()=>{
  const original=vi.mocked(communicationApi.points).getMockImplementation()!;
  vi.mocked(communicationApi.points).mockImplementation(async(t,f,s)=>{
   const page=await original(t,f,s);
   return {...page,items:page.items.map((point)=>({...point,description:f.generation==='wire-a-new-boot'?'新进程点位快照':'旧进程点位快照'}))};
  });
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'接收点位'}));
  await screen.findByText('旧进程点位快照');
  await user.click(screen.getByRole('checkbox',{name:'自动刷新（2秒）'}));
  expect(screen.getByText(/^点位快照：/)).toHaveTextContent('自动刷新已暂停');
  let resolveStatus!:(value:CommunicationStatus)=>void;
  vi.mocked(communicationApi.status).mockImplementationOnce(()=>new Promise<CommunicationStatus>((resolve)=>{resolveStatus=resolve;}));
  const count=vi.mocked(communicationApi.points).mock.calls.length;
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await waitFor(()=>expect(vi.mocked(communicationApi.points).mock.calls.length).toBeGreaterThan(count));
  await act(async()=>{resolveStatus({...status(),generation:'wire-a-new-boot'});});
  await screen.findByText('新进程点位快照');
  expect(screen.queryByText('旧进程点位快照')).not.toBeInTheDocument();
  const pointCalls = vi.mocked(communicationApi.points).mock.calls;
  expect(pointCalls[pointCalls.length - 1]?.[1].generation).toBe('wire-a-new-boot');
  expect(screen.getByRole('checkbox',{name:'自动刷新（2秒）'})).not.toBeChecked();
 });

 it('clears old frame details and pins when the communication process restarts',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await user.click(await screen.findByRole('button',{name:'查看报文'}));
  await user.click(screen.getByRole('button',{name:'下一页'}));
  vi.mocked(communicationApi.status).mockResolvedValue({...status(),generation:'wire-a-new-boot'});
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await screen.findByText(/通信进程已重启，已清除旧报文窗口和详情/);
  await waitFor(()=>{
    const calls = vi.mocked(communicationApi.frames).mock.calls;
    expect(calls[calls.length - 1]?.[1]).toMatchObject({offset:0,generation:'wire-a-new-boot',before_sequence:undefined});
  });
  expect(screen.queryByRole('region',{name:'报文 #25 详情'})).not.toBeInTheDocument();
 });

 it('clears old port frame context when runtime configuration removes the selected port',async()=>{
  const user=setup();await screen.findByText('当前运行配置');
  await user.click(screen.getByRole('tab',{name:'原始收发报文'}));
  await user.click(await screen.findByRole('button',{name:'查看报文'}));
  await user.click(screen.getByRole('button',{name:'下一页'}));
  const next=status();next.ports=[{...next.ports[0],port_id:'standby',device:'/dev/not-a-real-backup'}];
  vi.mocked(communicationApi.status).mockResolvedValue(next);
  await user.click(screen.getByRole('button',{name:'刷新状态'}));
  await waitFor(()=>expect(screen.getByRole('combobox',{name:'物理串口'})).toHaveValue('standby'));
  await waitFor(()=>{
    const calls = vi.mocked(communicationApi.frames).mock.calls;
    expect(calls[calls.length - 1]?.[1]).toMatchObject({port_id:'standby',offset:0,before_sequence:undefined});
  });
  expect(screen.queryByRole('region',{name:'报文 #25 详情'})).not.toBeInTheDocument();
  expect(screen.getByText(/原选串口已不在当前运行配置中/)).toBeVisible();
 });
});

it('separates the last completed payload from pending inputs and disables single writes in atomic mode', async () => {
  const data = status();
  const port = data.ports[0];
  port.enabled = true;
  port.receive_state = 'Open';
  Object.assign(port.transmit!, {
    transmit_enabled: true, input_mode: 'atomic', single_write_allowed: false, send_ready: true,
    received_inputs: 74, missing_inputs: 0, filled_inputs: 0, complete_writes: 1, last_complete_filled_inputs: 73,
    revision: 17, last_complete_revision: 16, transmit_state: 'draining', change_pending: true,
  });
  vi.mocked(communicationApi.status).mockResolvedValue(data);
  const user = setup();
  await screen.findByText('当前运行配置');
  const previous = within(screen.getByRole('region', { name: '上一包' }));
  const pending = within(screen.getByRole('region', { name: '下一包' }));
  expect(previous.getByText('写出包的输入版本').nextElementSibling).toHaveTextContent('16');
  expect(pending.getByText('最新输入版本').nextElementSibling).toHaveTextContent('17');
  expect(pending.getByText('候选包与上一包不同')).toBeVisible();
  expect(screen.queryByText(/输入已更新|有最新值待发送/)).toBeNull();
  expect(screen.getByRole('region', { name: '输入来源' })).toHaveTextContent('在途包内容已固定');
  expect(screen.getByText('当前待发补齐').nextElementSibling).toHaveTextContent('0 项');
  expect(screen.getByText('上次完整写出时补齐').nextElementSibling).toHaveTextContent('73 项');
  await user.click(screen.getByRole('tab', { name: '发送输入' }));
  const row = await screen.findByRole('row', { name: /DATA_Buildings_91UBH_Fire/ });
  expect(row).toHaveTextContent('仅允许整包提交');
  expect(row).not.toHaveTextContent('可写输入');
  expect(within(row).getByRole('button',{name:'复制管理端 NodeId'})).toHaveAttribute('title', expect.stringContaining('ns=2;s=DATA_Buildings_91UBH_Fire'));
});

it('opens the configuration directly and clears RX search when switching to TX', async () => {
  const user = setup();
  await screen.findByText('当前运行配置');
  expect(screen.getByRole('link',{name:'配置与安全启停'})).toHaveAttribute('href','/sources?operations=wire-a');
  expect(screen.queryByRole('tab',{name:'配置与进程'})).toBeNull();
  await user.click(screen.getByRole('tab',{name:'接收点位'}));
  await user.type(screen.getByLabelText('搜索通信点位'), 'RXvalue{Enter}');
  await user.click(screen.getByRole('tab',{name:'发送输入'}));
  expect(screen.getByLabelText('搜索通信点位')).toHaveValue('');
  await waitFor(() => {
    const calls = vi.mocked(communicationApi.points).mock.calls;
    expect(calls[calls.length - 1]?.[1]).toMatchObject({direction:'tx',q:'',offset:0});
  });
});

it('shows unknown historical metadata and never rounds an unsafe input revision', async () => {
  const data = status();
  Object.assign(data.ports[0].transmit!, { complete_writes: 1, revision: Number.MAX_SAFE_INTEGER + 1 });
  vi.mocked(communicationApi.status).mockResolvedValue(data);
  const user = setup();
  await screen.findByText('当前运行配置');
  const previous = within(screen.getByRole('region', { name: '上一包' }));
  expect(previous.getByText('上次完整写出时补齐').nextElementSibling).toHaveTextContent('下级未提供');
  expect(previous.getByText('写出包的输入版本').nextElementSibling).toHaveTextContent('下级未提供');
  expect(screen.getByText('最新输入版本').nextElementSibling).toHaveTextContent('无法精确显示');
  await user.click(screen.getByRole('checkbox', { name: '自动刷新（2秒）' }));
  expect(screen.queryByText('当前待发补齐')).toBeNull();
  expect(screen.getByText('快照待发补齐').nextElementSibling).toHaveTextContent('尚未就绪');
});

it('distinguishes client input from an unwritten placeholder without attributing a wire value to either', async () => {
  const original = vi.mocked(communicationApi.points).getMockImplementation()!;
  vi.mocked(communicationApi.points).mockImplementation(async (target, filter, signal) => {
    const page = await original(target, filter, signal);
    return { ...page, items: [
      { ...page.items[0], quality: 'Waiting' },
      { ...page.items[0], name: 'DATA.Actual', quality: 'Good' },
    ] };
  });
  const user = setup();
  await user.click(await screen.findByRole('tab', { name: '发送输入' }));
  expect(await screen.findByText('未写入 · 占位值')).toBeVisible();
  expect(screen.getByText('客户端输入')).toBeVisible();
  expect(screen.getByText('输入值 / 来源')).toBeInTheDocument();
  await user.click(screen.getByRole('checkbox', { name: '自动刷新（2秒）' }));
  expect(screen.getByText('快照中的客户端输入')).toBeVisible();
});

it('describes a default-only first candidate without claiming a new client write', async () => {
  const data = status();
  const port = data.ports[0];
  Object.assign(port, { enabled: true, receive_state: 'Open' });
  Object.assign(port.transmit!, { transmit_enabled: true, send_ready: true, change_pending: true,
    send_on_change: true, send_wait_reason: '', complete_writes: 0, received_inputs: 0, filled_inputs: 74 });
  vi.mocked(communicationApi.status).mockResolvedValue(data);
  const user = setup();
  const pending = await screen.findByRole('region', { name: '下一包' });
  expect(pending).toHaveTextContent('首次组包 · 全部使用默认值补齐');
  expect(screen.queryByText(/输入已更新|有最新值待发送/)).toBeNull();
  await user.click(screen.getByRole('tab', { name: '发送输入' }));
  expect(screen.getByText(/首次组包/)).toHaveTextContent('等待串口空闲');
  expect(screen.queryByText(/输入已更新/)).toBeNull();
});

it('copies raw frame HEX using execCommand fallback on HTTP intranet without navigator.clipboard', async () => {
  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
  const originalExec = Object.getOwnPropertyDescriptor(document, 'execCommand');
  const execMock = vi.fn(() => true);
  try {
    const user = setup();
    // userEvent.setup() installs a navigator.clipboard stub; clear it afterwards
    // so this test exercises the HTTP intranet execCommand('copy') fallback.
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined });
    Object.defineProperty(document, 'execCommand', { configurable: true, value: execMock });
    await screen.findByText('当前运行配置');
    await user.click(screen.getByRole('tab', { name: '原始收发报文' }));
    await user.click(await screen.findByRole('button', { name: '查看报文' }));
    await user.click(screen.getByRole('button', { name: '复制原始报文' }));
    expect(await screen.findByText('已复制原始报文')).toBeInTheDocument();
    expect(execMock).toHaveBeenCalledWith('copy');
  } finally {
    if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard); else Reflect.deleteProperty(navigator, 'clipboard');
    if (originalExec) Object.defineProperty(document, 'execCommand', originalExec); else Reflect.deleteProperty(document, 'execCommand');
  }
});

it('downgrades top port status badge to unknown snapshot when status becomes stale and never marks Disabled as bad', async () => {
  const data = status();
  data.ports[0].enabled = true;
  data.ports[0].receive_state = 'Open';
  vi.mocked(communicationApi.status).mockResolvedValueOnce(data).mockRejectedValueOnce(new Error('通信中断'));
  const user = setup();
  await screen.findByText('当前运行配置');
  const controls = screen.getByRole('region', { name: '通信查看控制' });
  expect(controls.querySelector('.status-badge.status-good')).toHaveTextContent('串口已打开');
  await user.click(screen.getByRole('button', { name: '刷新状态' }));
  await screen.findByText(/已有数据是上次成功快照/);
  expect(controls.querySelector('.status-badge.status-good')).toBeNull();
  expect(controls.querySelector('.status-badge.status-unknown')).toHaveTextContent('快照：串口已打开');
});

it('keeps Disabled port summary card neutral and renders rx-only diagnostic grid when transmit is absent', async () => {
  const data = status();
  delete data.ports[0].transmit;
  vi.mocked(communicationApi.status).mockResolvedValue(data);
  setup();
  await screen.findByText('当前运行配置');
  const summary = screen.getByRole('group', { name: '通信数据摘要' });
  const portCard = within(summary).getByText('串口状态').parentElement!;
  expect(portCard).toHaveAttribute('data-tone', 'neutral');
  expect(summary.querySelector('[data-tone="bad"]')).toBeNull();
  const overview = screen.getByRole('region', { name: '通信运行概览' });
  expect(overview.querySelector('.communication-diagnostic-grid.is-rx-only')).not.toBeNull();
});
