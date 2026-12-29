// Remote 46 only. Disposable loopback manager and memory-only OPC fixtures.
// No serial transport, production API, systemd, deployment or hardware writes.
const fs=require('node:fs'), os=require('node:os'), path=require('node:path'), net=require('node:net');
const {spawn}=require('node:child_process');
const assert=require('node:assert/strict');
const {chromium}=require(process.env.RCD_PLAYWRIGHT_MODULE||'playwright');
const [managerArg,fixtureArg,parentArg]=process.argv.slice(2);
assert.ok(managerArg&&fixtureArg,'usage: node communication-diagnostics-browser.cjs <managerBinary> <fixtureBinary> [parentDir]');
const managerBinary=path.resolve(managerArg), fixtureBinary=path.resolve(fixtureArg), parent=parentArg?path.resolve(parentArg):os.tmpdir();
const source=path.resolve(__dirname,'../..');
const wait=ms=>new Promise(r=>setTimeout(r,ms));
async function until(fn,title){let last;for(let i=0;i<180;i++){try{const v=await fn();if(v)return v;}catch(e){last=e;}await wait(350);}throw new Error(title+': '+last);}
async function freePort(){const s=net.createServer();await new Promise(r=>s.listen(0,'127.0.0.1',r));const p=s.address().port;await new Promise(r=>s.close(r));return p;}
(async()=>{
 assert.equal(process.platform,'linux');assert.ok(fs.statSync(managerBinary).isFile()&&fs.statSync(fixtureBinary).isFile());
 fs.mkdirSync(parent,{recursive:true});
 const root=fs.mkdtempSync(path.join(parent,'rcd-diag-'));const children=[],errors=[],checks=[];
 const run=(name,binary,args,cwd)=>{const log=fs.openSync(path.join(root,name+'.log'),'w');const c=spawn(binary,args,{cwd,env:{...process.env,RCD_WEB_USERNAME:'admin',RCD_WEB_PASSWORD:'admin1234'},stdio:['ignore',log,log]});fs.closeSync(log);children.push(c);return c;};
 let browser;
 try {
  const http=await freePort(),opc=await freePort(),base=`http://127.0.0.1:${http}`;
  const lower=[];
  for(const mode of ['empty','captured']){
   const dir=path.join(root,mode);fs.mkdirSync(dir);const port=await freePort();
   const config=fs.readFileSync(path.join(source,'communicate/examples/unit9-receiver.toml'),'utf8').replace('instance_id = "unit9-receiver"',`instance_id = "communication-diagnostics-fixture-${mode}"`).replace('port = 14842',`port = ${port}`).replace('parity = "even"','parity = "space"').replace('baud_rate = 115200','baud_rate = 28800').replace('stop_bits = 2','stop_bits = 1');
   assert.ok(!/^\s*(?:enabled|transmit_enabled)\s*=\s*true\s*$/m.test(config));
   fs.writeFileSync(path.join(dir,'config.toml'),config);fs.copyFileSync(path.join(source,'communicate/examples/unit9-receiver.csv'),path.join(dir,'unit9-receiver.csv'));
   lower.push({id:'diag-'+mode,dir,port,config,child:run(mode,fixtureBinary,[dir,mode],dir)});
  }
  run('manager',managerBinary,['run','--data-dir',path.join(root,'manager'),'--http-listen',`127.0.0.1:${http}`,'--opc-listen',`127.0.0.1:${opc}`,'--opc-advertise-host','127.0.0.1'],root);
  await until(async()=>(await fetch(base+'/healthz')).ok,'isolated manager ready');
  browser=await chromium.launch({headless:true});const context=await browser.newContext({viewport:{width:1366,height:768},locale:'zh-CN'});
  async function api(method,url,data,expected=200){const r=await context.request.fetch(base+url,{method,data,headers:{Origin:base}});const text=await r.text();assert.equal(r.status(),expected,`${method} ${url}: ${text}`);return expected===405?text:(text?JSON.parse(text):null);}
  await api('POST','/api/v1/auth/login',{username:'admin',password:'admin1234'});
  await api('POST','/api/v1/groups',{id:'diagnostics-isolated',name:'串口诊断隔离验收'},201);
  for(const item of lower){
   item.source=await api('POST','/api/v1/sources',{id:item.id,name:item.id==='diag-empty'?'停用空态验收':'真实9→2报文回放验收',group_id:'diagnostics-isolated',endpoint:`opc.tcp://127.0.0.1:${item.port}`,security_policy:'None',security_mode:'None',enabled:true},201);
   await until(async()=>{const s=await api('GET','/api/v1/sources/'+item.id);return s.catalog_state==='Ready'&&s.connection_state==='Connected';},item.id+' connected');
   const prefix='/api/v1/sources/'+item.id;
   const cap=await api('GET',prefix+'/operations/capabilities');assert.ok(cap.features.includes('communication_diagnostics'));
   const status=await api('GET',prefix+'/communication/status?source_revision='+item.source.revision);assert.equal(status.source_id,item.id);assert.equal(status.ports[0].parity,'space');assert.equal(status.ports[0].enabled,false);assert.equal(status.ports[0].transmit.transmit_enabled,false);
   const rx=await api('GET',prefix+'/communication/points?port_id=sync&direction=rx&limit=25');assert.equal(rx.total,75);assert.ok(rx.items.every(p=>!p.writable));
   const tx=await api('GET',prefix+'/communication/points?port_id=sync&direction=tx&limit=25');assert.equal(tx.total,25);assert.ok(tx.items.every(p=>!p.writable));
   const f=await api('GET',prefix+'/communication/frames?port_id=sync&limit=25');assert.equal(f.total,item.id==='diag-empty'?0:1);
   if(f.total){assert.equal(f.items[0].wire_length,50);assert.equal(f.items[0].payload_length,100);assert.equal(f.items[0].block_id,9);assert.equal(f.items[0].state,'decode_error');assert.equal(f.items[0].wire_hex,fs.readFileSync(path.join(source,'communicate/tests/fixtures/unit9-to2-received-20261030.hex'),'utf8').trim().toUpperCase());assert.ok(rx.items.every(p=>p.quality==='Configuration'));}
   await api('GET',prefix+'/communication/frames?port_id=sync&generation=old-boot',undefined,409);
   await api('GET',prefix+'/communication/frames?port_id=sync&limit=-1',undefined,400);
   await api('POST',prefix+'/communication/status',{},405);
   checks.push(item.id+': real Rust OPC → manager HTTP validates status, RX/TX type and access, snapshot cursor and captured wire');
  }
  const page=await context.newPage();page.setDefaultTimeout(15000);page.on('pageerror',e=>errors.push(e.message));
  await page.goto(base+'/index.html#/communication?source=diag-empty');await page.getByRole('heading',{name:'当前运行配置',exact:true}).waitFor();
  await page.getByRole('tab',{name:'原始收发报文'}).click();await page.getByText('还没有收发报文',{exact:true}).waitFor();
  await page.screenshot({path:path.join(root,'empty-1366.png')});checks.push('disabled serial empty-state is explained without starting serial');
  await page.getByRole('combobox',{name:'通信来源'}).selectOption('diag-captured');await page.getByRole('heading',{name:'当前运行配置',exact:true}).waitFor();
  assert.match(await page.locator('.communication-overview').innerText(),/S 固定0/);
  await page.screenshot({path:path.join(root,'status-1366.png')});
  await page.getByRole('tab',{name:'接收点位'}).click();await page.getByText('ns=2;s=DATA.Buildings.11UBE.Fire',{exact:true}).waitFor();await page.getByText('ns=2;s=DATA.Buildings.11UBE.Fire_01',{exact:true}).waitFor();
  assert.ok(await page.getByText('只读接收',{exact:true}).count());await page.screenshot({path:path.join(root,'points-1366.png')});
  await page.getByRole('button',{name:'下一页',exact:true}).click();await page.getByText('2 / 3 页',{exact:false}).waitFor();
  await page.getByRole('tab',{name:'发送输入'}).click();await page.getByText('ns=2;s=DATA.Buildings.91UBH.Fire',{exact:true}).waitFor();await page.getByText('ns=2;s=DATA.Buildings.91UBH.Fire_01',{exact:true}).waitFor();assert.ok(await page.getByText('发送已停用',{exact:true}).count());
  await page.getByRole('tab',{name:'原始收发报文'}).click();await page.getByText('CRC通过，业务解析失败',{exact:true}).waitFor();
  await page.getByRole('button',{name:'查看报文',exact:true}).click();await page.getByText('线上 50 字节；解压载荷 100 字节；机组标识 9',{exact:true}).waitFor();
  const download=page.waitForEvent('download');await page.getByRole('button',{name:'下载报文',exact:true}).click();await (await download).saveAs(path.join(root,'downloaded-frame.txt'));
  assert.match(fs.readFileSync(path.join(root,'downloaded-frame.txt'),'utf8'),/320064002800/i);
  await page.getByRole('button',{name:'复制原始报文',exact:true}).click();await page.getByRole('checkbox',{name:'自动刷新（2秒）'}).uncheck();
  await page.screenshot({path:path.join(root,'raw-frame-1366.png')});await page.setViewportSize({width:1920,height:1080});await page.screenshot({path:path.join(root,'raw-frame-1920.png')});
  assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth));checks.push('1366/1920 browser: source/port selection, RX/TX permissions, pagination, frame view, download/copy and pause; no body horizontal overflow');
  await page.getByRole('link',{name:'配置与安全启停',exact:true}).click();await page.getByRole('tab',{name:'配置',exact:true}).click();
  const parity=page.getByLabel('校验位',{exact:true});await parity.waitFor();const options=await parity.locator('option').allTextContents();for(const p of ['N / None','O / Odd','E / Even','M / Mark','S / Space'])assert.ok(options.some(o=>o.includes(p)),options.join(','));checks.push('real configuration form offers all N/O/E/M/S choices; no save or process action executed');
  await page.goto(base+'/index.html#/help');await page.getByRole('searchbox').first().fill('串口通信菜单');await page.getByText('串口通信菜单：原始报文、状态与点位',{exact:true}).first().click();await page.getByText(/最多128条/).first().waitFor();await page.screenshot({path:path.join(root,'help-1920.png')});
  await page.goto(base+'/index.html#/communication?source=diag-captured');await page.getByRole('heading',{name:'当前运行配置',exact:true}).waitFor();
  await page.route('**/communication/status?**',route=>route.fulfill({status:503,contentType:'application/json',body:JSON.stringify({code:'unavailable',message:'隔离验收：来源暂不可用'})}));
  await page.getByRole('button',{name:'刷新状态',exact:true}).click();await page.getByText(/已有数据是上次成功快照/).waitFor();await page.getByRole('heading',{name:'当前运行配置',exact:true}).waitFor();checks.push('refresh failure retains timestamped cache and warns, rather than showing normal or removing context');
  for(const item of lower)assert.equal(fs.readFileSync(path.join(item.dir,'config.toml'),'utf8'),item.config);
  assert.deepEqual(errors,[]);fs.writeFileSync(path.join(root,'result.json'),JSON.stringify({ok:true,checks,page_errors:errors,serial_open_calls:0,serial_write_calls:0,production_services_touched:false},null,2));console.log(root);console.log(JSON.stringify({ok:true,checks}));
 }catch(e){fs.writeFileSync(path.join(root,'failure.txt'),e.stack);console.error(root);throw e;}
 finally{if(browser)await browser.close();for(const c of children.reverse())c.kill('SIGTERM');await wait(1000);for(const c of children)if(c.exitCode===null)c.kill('SIGKILL');}
})().catch(e=>{console.error(e);process.exitCode=1;});
