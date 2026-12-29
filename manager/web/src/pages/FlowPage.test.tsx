import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest';
import { MemoryRouter } from 'react-router-dom';
import App from '../App';
import { flowFixture } from '../features/flow/fixture';

const canvasProps=vi.hoisted(()=>({live:false,paused:false}));
vi.mock('../features/flow/FlowCanvas',()=>({laneY:(i:number,n:number)=>48+(i+0.5)*(654/Math.max(n,1)),default:(props:{live:boolean;paused:boolean})=>{Object.assign(canvasProps,props);return <canvas data-testid="flow-canvas"/>;}}));
const matrixProps=vi.hoisted(()=>({live:false,paused:false,sources:[] as unknown[],frames:[] as {sources:Record<string,{delta:number}>}[]}));
const resetMatrix=()=>Object.assign(matrixProps,{live:false,paused:false,sources:[],frames:[]});
vi.mock('../features/flow/MatrixCanvas',()=>({default:(props:typeof matrixProps)=>{Object.assign(matrixProps,props);return <canvas data-testid="matrix-canvas"/>;}}));
let fetchMock: ReturnType<typeof vi.fn>;
beforeAll(async()=>{await import('./FlowPage');});
beforeEach(()=>{
  fetchMock=vi.fn(async(input:RequestInfo|URL)=>new Response(JSON.stringify(String(input).includes('/points?')?{items:[{id:'9CYE91GH201_READY',type:'UInt32',value:1,status:0}],total:1,offset:0}:flowFixture()),{status:200,headers:{'Content-Type':'application/json'}}));
  vi.stubGlobal('fetch',fetchMock);
});
afterEach(()=>{vi.unstubAllGlobals();window.localStorage.clear();});
function mount(existing?:QueryClient,entry='/flow'){const client=existing??new QueryClient({defaultOptions:{queries:{retry:false,gcTime:0}}});const view=render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[entry]}><App/></MemoryRouter></QueryClientProvider>);return Object.assign(client,{unmount:view.unmount});}
it('does not present an old query-cache snapshot as a fresh connection',async()=>{
  const client=new QueryClient({defaultOptions:{queries:{retry:false,gcTime:60000}}});
  const data=flowFixture();data.sources[0].connected=false;data.sources[0].ports[0].devices[0].state=5;
  client.setQueryData(['public-flow'],data,{updatedAt:Date.now()-60000});
  fetchMock.mockImplementation(()=>new Promise(()=>{}));
  mount(client);
  await screen.findByText('监视已断开 / 状态过期',{exact:false},{timeout:3000});
  expect(canvasProps.live).toBe(false);
  expect(screen.getByRole('alert')).toHaveTextContent('最后收到的快照');
  expect(screen.getByText('0 站')).toBeInTheDocument();
  client.clear();
});
it('opens without login, only calls public GET APIs and shows real route labels',async()=>{
  mount();expect(await screen.findByRole('heading',{name:'RCD 数据流监视'})).toBeInTheDocument();
  expect(await screen.findByText('监视连接正常',{exact:false})).toBeInTheDocument();
  expect(screen.getByText('组态客户端')).toBeInTheDocument();expect(screen.queryByLabelText('密码')).not.toBeInTheDocument();
  for(const [path,options] of fetchMock.mock.calls){expect(String(path)).toContain('/api/v1/public/flow');expect((options as RequestInit|undefined)?.method??'GET').toBe('GET');expect((options as RequestInit).credentials).toBe('omit');}
});
it('supports source detail, actual point values and keyboard closing',async()=>{
  mount();await screen.findByText('监视连接正常',{exact:false});
  fireEvent.click(screen.getByRole('button',{name:/采集主机46/}));
  expect(await screen.findByRole('dialog')).toBeInTheDocument();
  expect(await screen.findByText('9CYE91GH201_READY')).toBeInTheDocument();expect(screen.getByLabelText('筛选串口')).toBeInTheDocument();
  fireEvent.keyDown(window,{key:'Escape'});expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
});
it('stops data activity on failure, retains snapshot and pauses visuals independently',async()=>{
  const client=mount();await screen.findByText('监视连接正常',{exact:false});
  fireEvent.click(screen.getByRole('button',{name:/暂停动画/}));expect(canvasProps.paused).toBe(true);
  fetchMock.mockRejectedValue(new Error('offline'));
  await act(async()=>{await client.invalidateQueries({queryKey:['public-flow']});});
  await waitFor(()=>expect(canvasProps.live).toBe(false));
  expect(screen.getByRole('alert')).toHaveTextContent('最后收到的快照');expect(screen.getByRole('button',{name:/采集主机46/})).toBeInTheDocument();
});
it('switches to the routing matrix, remembers it and lets the address choose',async()=>{
  const first=mount();await screen.findByText('监视连接正常',{exact:false});
  expect(screen.getByRole('button',{name:'管线'})).toHaveAttribute('aria-pressed','true');
  fireEvent.click(screen.getByRole('button',{name:'矩阵'}));
  expect(await screen.findByLabelText('来源吞吐轨迹与会话选源矩阵')).toBeInTheDocument();
  expect(screen.queryByTestId('flow-canvas')).not.toBeInTheDocument();
  expect(screen.getByText('事件时间线')).toBeInTheDocument();expect(screen.getByText('站点阵列')).toBeInTheDocument();
  expect(window.localStorage.getItem('rcd.flow.view')).toBe('matrix');
  first.unmount();first.clear();resetMatrix();
  const second=mount();await screen.findByText('监视连接正常',{exact:false});
  expect(screen.getByRole('button',{name:'矩阵'})).toHaveAttribute('aria-pressed','true');
  expect(matrixProps.live).toBe(true);expect(matrixProps.sources).toHaveLength(1);
  second.unmount();second.clear();
  mount(undefined,'/flow?view=pipeline');await screen.findByText('监视连接正常',{exact:false});
  expect(screen.getByTestId('flow-canvas')).toBeInTheDocument();
});
it('opens source detail from a matrix row',async()=>{
  mount(undefined,'/flow?view=matrix');await screen.findByText('监视连接正常',{exact:false});
  fireEvent.click(screen.getByRole('button',{name:/采集主机46/}));
  expect(await screen.findByRole('dialog')).toBeInTheDocument();
  expect(await screen.findByText('9CYE91GH201_READY')).toBeInTheDocument();
});
it('adds one trace column per new snapshot and ignores a repeated cached one',async()=>{
  resetMatrix();
  const client=mount(undefined,'/flow?view=matrix');await screen.findByText('监视连接正常',{exact:false});
  await act(async()=>{await client.invalidateQueries({queryKey:['public-flow']});});
  await act(async()=>{await client.invalidateQueries({queryKey:['public-flow']});});
  expect(matrixProps.frames).toHaveLength(0);
  const next=flowFixture();next.generated_at='2026-10-24T10:00:01Z';next.sources[0].samples='150';
  fetchMock.mockImplementation(async()=>new Response(JSON.stringify(next),{status:200,headers:{'Content-Type':'application/json'}}));
  await act(async()=>{await client.invalidateQueries({queryKey:['public-flow']});});
  await waitFor(()=>expect(matrixProps.frames).toHaveLength(1));
  expect(matrixProps.frames[0].sources['rcd-46'].delta).toBe(50);
});
it('shows disconnected notice instead of infinite loading when opening source detail while stale',async()=>{
  const client=new QueryClient({defaultOptions:{queries:{retry:false,gcTime:60000}}});
  client.setQueryData(['public-flow'],flowFixture(),{updatedAt:Date.now()-60000});
  fetchMock.mockImplementation(()=>new Promise(()=>{}));
  mount(client);
  await screen.findByText('监视已断开 / 状态过期',{exact:false},{timeout:3000});
  fireEvent.click(screen.getByRole('button',{name:/采集主机46/}));
  expect(await screen.findByRole('dialog')).toBeInTheDocument();
  expect(screen.getByText(/监视连接已断开，暂无法读取实时点位/)).toBeInTheDocument();
  expect(screen.queryByText('正在读取点位…')).not.toBeInTheDocument();
  client.clear();
});
it('keeps the top-right link back to management console and skips anchor DOM re-measurement on steady 1Hz updates',async()=>{
  const client=mount();
  await screen.findByText('监视连接正常',{exact:false});
  const backLink=screen.getByRole('link',{name:/进入管理/});
  expect(backLink).toHaveAttribute('href','#/')
  const scene=screen.getByLabelText('采集、管理处理和客户端数据流拓扑');
  const rectSpy=vi.spyOn(scene,'getBoundingClientRect').mockReturnValue({
    x:0,y:0,left:0,top:0,right:1680,bottom:750,width:1680,height:750,toJSON:()=>({}),
  } as DOMRect);
  const querySpy=vi.spyOn(scene,'querySelectorAll');
  const next=flowFixture();
  next.generated_at='2026-10-24T10:00:02Z';
  next.sources[0].samples='240';
  fetchMock.mockImplementation(async()=>new Response(JSON.stringify(next),{status:200,headers:{'Content-Type':'application/json'}}));
  await act(async()=>{await client.invalidateQueries({queryKey:['public-flow']});});
  await waitFor(()=>expect(fetchMock).toHaveBeenCalledTimes(2));
  expect(rectSpy).not.toHaveBeenCalled();
  expect(querySpy).not.toHaveBeenCalled();

  const originalHeight=window.innerHeight;
  try {
    Object.defineProperty(window,'innerHeight',{configurable:true,value:originalHeight+120});
    act(()=>{fireEvent(window,new Event('resize'));});
    await waitFor(()=>expect(querySpy).toHaveBeenCalledTimes(1));
  } finally {
    Object.defineProperty(window,'innerHeight',{configurable:true,value:originalHeight});
    rectSpy.mockRestore();
    querySpy.mockRestore();
  }
});
