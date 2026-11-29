(function () {
  'use strict';
  const A=App,M=Management,R=A.Repo,t=A.t,esc=A.esc,$=s=>document.querySelector(s);
  const QUEUE_PAGE=10;
  let queueShown=QUEUE_PAGE,data=null,minutes=60,repos=null,queueError='',queueBusy=false,controller=null,instances=null;
  // Time windows: minute data up to 24 hours, hour data beyond (shared by all instances).
  const WINDOWS=[[15,'15 分钟','15 min',1],[60,'1 小时','1 hour',1],[1440,'24 小时','24 hours',60],[4320,'72 小时','72 hours',60],[10080,'1 周','1 week',360],[43200,'1 个月','1 month',1440]];
  const windowOf=m=>WINDOWS.find(w=>w[0]===m)||WINDOWS[1];
  const KIND={prepare:['更新索引','Prepare'],sync:['同步','Sync'],index:['建索引','Index']};
  const ORDER={running:0,queued:1,failed:2,succeeded:3,canceled:4,cancelled:4};
  const cell=(label,value)=>'<div><div class="type-fig">'+label+'</div><div class="mt-1.5 text-[14px]">'+value+'</div></div>';
  const percent=x=>Number.isFinite(x)?x.toFixed(1)+'%':'-';
  function span(ms){if(!Number.isFinite(ms)||ms<0)return '-';if(ms<1000)return '<1s';const s=Math.round(ms/1000);if(s<60)return s+'s';const m=Math.round(s/60);if(m<60)return m+'m';return Math.floor(m/60)+'h'+(m%60?m%60+'m':'');}
  function ago(x){if(!A.validTime(x))return '-';const s=Math.max(0,Math.round((Date.now()-Date.parse(x))/1000));return s<60?t(s+' 秒前',s+'s ago'):s<3600?t(Math.round(s/60)+' 分钟前',Math.round(s/60)+'m ago'):t(Math.round(s/3600)+' 小时前',Math.round(s/3600)+'h ago');}
  function allJobs(){return repos?repos.flatMap(r=>R.currentJobs(r).map(j=>({...j,repo:r.name}))):null;}

  function health(){
    if(data?.credential_warnings?.length)return data.credential_warnings.map(w=>{
      const name={git:'Git',github:'GitHub'}[w.kind]||w.kind;
      const expired=w.state==='expired'||w.state==='invalid'||w.state==='unreadable';
      const days=w.expires_at?Math.max(0,Math.ceil((Date.parse(w.expires_at)-Date.now())/86400000)):0;
      const text=expired?t('全局 '+name+' 凭证已经失效，请尽快更新','Global '+name+' credential is invalid or expired; update it soon'):w.state==='unavailable'?t('全局凭证状态暂时无法读取','Global credential status is unavailable'):t('全局 '+name+' 凭证即将于 '+days+' 天后失效，请更新','Global '+name+' credential expires in '+days+' days; update it');
      return '<span class="block '+(expired?'text-danger':'text-warn')+'">'+esc(text)+'</span>';
    }).join('');
    if(!repos)return t('服务正常','Service is up');
    const count=s=>repos.filter(r=>R.state(r)===s).length, stale=count('stale'), preparing=count('preparing'), failed=count('failed'), missing=count('missing');
    const parts=[];
    if(stale)parts.push(t(stale+' 个仓库更新失败，仍可搜旧版本',stale+(stale>1?' repositories':' repository')+' failed to update; older versions still searchable'));
    if(failed)parts.push(t(failed+' 个仓库准备失败，暂时不能搜索',failed+(failed>1?' repositories':' repository')+' failed to prepare and cannot be searched yet'));
    if(missing)parts.push(t(missing+' 个仓库需要重新同步',missing+(missing>1?' repositories need':' repository needs')+' a new sync'));
    if(preparing)parts.push(t(preparing+' 个仓库正在首次准备',preparing+(preparing>1?' repositories are':' repository is')+' being prepared for the first time'));
    return (parts.length?t('服务正常：','Service is up: '):t('服务正常，所有仓库都可以搜索','Service is up and every repository is searchable'))+parts.join(t('；','. '))+(parts.length?' <a href="/sourcegraph/repos" class="text-muted underline-offset-2 hover:text-ink hover:underline">'+t('查看仓库','See repositories')+'</a>':'');
  }
  function render(){
    $('#query-errors-link').classList.toggle('hidden',!App.canManage());
    $('#win').innerHTML=WINDOWS.map(w=>'<button data-w="'+w[0]+'" class="rounded-[6px] px-2.5 py-1 '+(minutes===w[0]?'bg-card text-ink shadow-sm':'text-muted hover:text-ink')+'">'+t(w[1],w[2])+'</button>').join('');
    $('#win').querySelectorAll('[data-w]').forEach(b=>b.onclick=()=>{minutes=+b.dataset.w;render();poller.refresh();});
    if(!data){$('#headline').textContent=t('运行情况','Status');$('#health').innerHTML='';renderInstances();renderQueue();return;}
    const d=M.aggregate(data,minutes);
    $('#headline').textContent=t('过去 '+windowOf(minutes)[1]+'完成了 '+d.requests.toLocaleString()+' 次查询',d.requests.toLocaleString()+' queries completed in the last '+windowOf(minutes)[2]);
    $('#health').innerHTML=health();
    $('#updated').textContent=t('更新于 ','updated ')+A.clock(data.sampled_at);
    const jobs=allJobs(), running=jobs?jobs.filter(j=>j.state==='running').length:0, queued=jobs?jobs.filter(j=>j.state==='queued').length:0;
    $('#reader-prepare').textContent=readerLine(data,jobs,d);
    const p95=d.p95===null?'':(d.p95Overflow?' > ':' ≤ ')+d.p95+' ms';
    const figs=[
      ['f-req',d.requests.toLocaleString(),'',t('请求 · search、read 与 read_many','requests · search, read and read_many')],
      ['f-avg',d.average===null?'-':String(Math.round(d.average)),'ms',t('平均耗时','mean time')+(p95?' · P95'+p95:'')+(d.max!==null?t(' · 最大 ',' · max ')+d.max+' ms':'')],
      ['f-err',d.rate===null?'-':d.rate.toFixed(1),'%',t('错误率','error rate')],
      ['f-job',jobs?String(running+queued):'-','',jobs?t('活动任务 · '+running+' 运行 '+queued+' 排队','active jobs · '+running+' running, '+queued+' queued'):t('活动任务','active jobs')]
    ];
    if(!$('#f-req'))$('#figs').innerHTML=figs.map(f=>'<div><div class="font-display text-[40px] font-medium leading-none tracking-tight"><span id="'+f[0]+'"></span><span id="'+f[0]+'-u" class="ml-1 text-[18px] text-muted"></span></div><div class="type-fig mt-2" id="'+f[0]+'-l"></div></div>').join('');
    figs.forEach(f=>{A.roll($('#'+f[0]),f[1]);$('#'+f[0]+'-u').textContent=f[1]==='-'?'':f[2];$('#'+f[0]+'-l').textContent=f[3];});
    // First and last bars sit flush with the content edges so the figures above line up with them.
    const step=windowOf(minutes)[3],count=minutes/step;
    chartBars=Array.from({length:count},(_,i)=>({minute:d.start+i*step*60,requests:0,errors:0,warnings:0,total:0,average:null,max:null,ops:{}}));
    for(const b of d.series){const i=Math.floor((b.minute-d.start)/(step*60)),v=chartBars[i];if(!v)continue;v.requests+=b.requests;v.errors+=b.errors;v.warnings+=b.warnings||0;v.total+=(b.average||0)*b.requests;v.max=Math.max(v.max||0,b.max||0);for(const [op,n] of Object.entries(b.ops||{}))v.ops[op]=(v.ops[op]||0)+n;}
    chartBars.forEach(b=>{b.average=b.requests?b.total/b.requests:null;b.interval=step*60;});
    const max=Math.max(1,...chartBars.map(b=>b.requests)),bw=600/count*.64,x=i=>count>1?i*(600-bw)/(count-1):(600-bw)/2;
    $('#chart').setAttribute('role','img');$('#chart').setAttribute('aria-label',step>=1440?t('每天请求和失败次数','Requests and failures per day'):step>=60?t('每 '+(step/60)+' 小时请求和失败次数','Requests and failures per '+(step/60)+' hours'):t('每分钟请求和失败次数','Requests and failures per minute'));
    chartX=x;chartW=bw;
    // Each bar is the interval's requests at one scale, split from the bottom into
    // successful requests, errors (red) and warnings (yellow: requests for
    // unregistered repositories, sign-in required, outside a token's scope); errors and warnings are part of the requests.
    $('#chart').innerHTML=chartBars.map((b,i)=>{const h=b.requests/max*130,eh=b.errors/max*130,wh=b.warnings/max*130,nh=Math.max(0,h-eh-wh),seg=(y,hh,fill)=>hh?'<rect x="'+x(i)+'" y="'+y+'" width="'+bw+'" height="'+hh+'" rx="1" fill="'+fill+'"/>':'';return '<g data-bar="'+i+'"><rect data-track x="'+x(i)+'" y="10" width="'+bw+'" height="130" rx="1" fill="oklch(var(--ink) / '+(i===chartHover?'0.1':'0.045')+')"/>'+seg(140-nh,nh,'oklch(var(--ink) / 0.72)')+seg(140-nh-eh,eh,'oklch(var(--danger))')+seg(140-nh-eh-wh,wh,'oklch(var(--warn))')+'</g>';}).join('');
    if(chartHover!==null)chartTip(chartHover);
    $('#range').textContent=A.clock(new Date(d.start*1000).toISOString())+' – '+A.clock(new Date(d.end*1000).toISOString());
    // Figures cover all instances over the selected window; without the shared store the server answers with the responding instance's own figures (no window_minutes).
    const inst=data.instance_id?' '+shortID(data.instance_id):'';
    $('#stats-scope').textContent=data.window_minutes?t('全部实例 · 所选时间段 · 每 30 秒刷新','All instances · selected window · refreshes every 30s'):t('仅本实例'+inst+'（共享统计不可用）· 重启后重新统计 · 每 30 秒刷新','This instance only'+inst+' (shared statistics unavailable) · resets on restart · refreshes every 30s');
    renderInstances();renderQueue();
  }

  // Reader content preparation: tasks in progress (from the repositories read
  // for the queue) and requests and limits in the selected window
  // (by_revision prepare_content/reader/<result>).
  function readerLine(data,jobs,d){
    const counts={};for(const b of data.buckets||[]){if(b.minute_unix<d.start||b.minute_unix>d.end)continue;for(const [k,m] of Object.entries(b.by_revision||{}))if(k.startsWith('prepare_content/reader/'))counts[k.slice(23)]=(counts[k.slice(23)]||0)+(m.requests||0);}
    // failed counts tasks that ended in failure, already counted as accepted requests.
    const total=['accepted','joined','ready','limited','rejected'].reduce((a,k)=>a+(counts[k]||0),0),active=jobs?jobs.filter(j=>j.origin==='reader'&&(j.state==='running'||j.state==='queued')).length:null;
    if(!total&&!active)return '';
    return t('普通读者准备：','Reader preparation: ')+(active===null?'':t(active+' 个进行中 · ',active+' in progress · '))+t('过去 '+windowOf(minutes)[1]+' '+total+' 次请求，'+(counts.limited||0)+' 次限流，'+(counts.failed||0)+' 次失败',total+' requests in the last '+windowOf(minutes)[2]+', '+(counts.limited||0)+' limited, '+(counts.failed||0)+' failed');
  }

  // Hover a minute to see its requests, failures and timings.
  let chartBars=[],chartX=null,chartW=0,chartHover=null;
  const hm=sec=>A.clock(new Date(sec*1000).toISOString());
  function chartTip(i){
    const b=chartBars[i],tip=$('#chart-tip');if(!b){tip.classList.add('hidden');return;}
    const ops=Object.entries(b.ops||{}).filter(e=>e[1]>0).map(e=>esc(e[0])+' '+e[1]).join(' · ');
    const row=(k,v)=>'<div class="flex justify-between gap-6"><span class="text-muted">'+k+'</span><span class="font-mono">'+v+'</span></div>';
    tip.innerHTML='<div class="mb-1.5 font-mono text-[12px] text-muted">'+esc(hm(b.minute))+' – '+esc(hm(b.minute+b.interval))+'</div>'+(b.requests?
      row(t('请求','Requests'),b.requests+(ops?' <span class="text-muted">('+ops+')</span>':''))+row(t('失败','Failures'),b.errors?'<span class="text-danger">'+b.errors+'</span>':'0')+(b.warnings?row(t('警告 · 调用方（未登记、需登录、超出 Token 范围）','Warnings · caller side (not registered, sign-in, token scope)'),'<span class="text-warn">'+b.warnings+'</span>'):'')+row(t('平均耗时','Mean'),Math.round(b.average)+' ms')+row(t('最大耗时','Max'),b.max+' ms'):
      '<div class="text-muted">'+t('这一时段没有请求','No requests in this interval')+'</div>');
    tip.style.left=Math.min(92,Math.max(8,(chartX(i)+chartW/2)/6))+'%';tip.classList.remove('hidden');
  }
  function chartHoverAt(i){
    if(i===chartHover)return;chartHover=i;
    $('#chart').querySelectorAll('[data-track]').forEach((r,k)=>r.setAttribute('fill','oklch(var(--ink) / '+(k===i?'0.1':'0.045')+')'));
    if(i===null)$('#chart-tip').classList.add('hidden');else chartTip(i);
  }
  $('#chart').addEventListener('mousemove',e=>{
    if(!chartBars.length)return;const r=$('#chart').getBoundingClientRect(),px=(e.clientX-r.left)/r.width*600;
    let best=0;chartBars.forEach((_,i)=>{if(Math.abs(chartX(i)+chartW/2-px)<Math.abs(chartX(best)+chartW/2-px))best=i;});chartHoverAt(best);
  });
  $('#chart').addEventListener('mouseleave',()=>chartHoverAt(null));

  // Everyone sees the instance that answered; administrators see every instance with a recent heartbeat.
  // Expired indexes waiting for collection and the latest round's outcome.
  function collectionLine(c){
    if(!c||!A.validTime(c.last_run_at))return '';
    const reasons={round_budget_exhausted:t('本轮时间用尽','round budget used up'),registry_unavailable:t('读取仓库记录失败','registry unavailable'),remove_failed:t('删除文件失败','file removal failed'),manifest_scan_failed:t('扫描索引清单失败','manifest scan failed')};
    const pending=c.pending_generations?t('待回收索引 '+c.pending_generations+' 个 · '+M.bytes(c.pending_bytes),c.pending_generations+' expired indexes · '+M.bytes(c.pending_bytes)):t('无待回收索引','No expired indexes');
    const busy=c.busy_repositories?t('，'+c.busy_repositories+' 个仓库忙碌顺延',', '+c.busy_repositories+' busy, deferred'):'';
    const last=A.validTime(c.last_reclaim_at)?t('；上次回收 '+ago(c.last_reclaim_at),'; last reclaimed '+ago(c.last_reclaim_at)):'';
    const err=c.last_error?'<span class="text-warn" title="'+esc(ago(c.last_error_at))+'">'+t('；最近问题：','; last issue: ')+esc(reasons[c.last_error]||c.last_error)+'</span>':'';
    return '<div class="mt-1.5 truncate text-[12.5px] text-muted">'+esc(pending+busy+last)+err+'</div>';
  }
  // Instance list: one card per running instance (cluster member), joined with
  // its latest heartbeat sample; a card expands to the repositories of the
  // buckets it holds, drawn as a treemap sized by disk usage.
  let cluster=null,singleHost=false,catalogRows=null,expiredMembers=0,showAllEnded=false;const expanded=new Set();
  const shortID=id=>{const tail=String(id||'').split('/').pop()||String(id||'');return tail.slice(-6);};
  // Instance table: one row per running instance (cluster member) joined
  // with its latest heartbeat sample, columns aligned for comparison. A row
  // expands to the instance's disk and index collection and a dot field of
  // the repositories in its buckets (RepoField).
  const bucketOf=r=>String(r.repo_id||'').slice(0,2);
  function reposOf(m){
    if(singleHost&&catalogRows)return catalogRows.filter(r=>!r.deleted);
    if(!cluster||!catalogRows)return null;
    const mine=new Set(Object.entries(cluster.bucket_owners||{}).filter(([,o])=>o===m.id).map(([b])=>b));
    return catalogRows.filter(r=>!r.deleted&&mine.has(bucketOf(r)));
  }
  const bytesOf=r=>r.disk_usage&&r.disk_usage.bytes||0;
  // Cluster-wide storage, computed by the leader (or this single instance).
  const DEFAULT_CAPACITY=10000*2**30;
  function storageSummary(obs){
    const leader=cluster&&(obs||[]).find(o=>o.instance_id===cluster.leader);
    return (leader&&leader.payload&&leader.payload.storage_summary)||(data&&data.storage_summary)||null;
  }
  function capacityOf(sum){return sum&&sum.capacity_bytes>0?sum.capacity_bytes:DEFAULT_CAPACITY;}
  // Storage bar: this instance (dark), other instances (light), remaining (track).
  function storageBar(local,all,cap){
    const w=v=>Math.min(100,Math.max(0,v/cap*100));
    return '<span class="ml-2 inline-flex h-[3px] w-12 overflow-hidden rounded-full bg-ink/[0.08] align-middle"><span class="block h-full bg-ink/70" style="width:'+w(local)+'%"></span><span class="block h-full bg-ink/25" style="width:'+Math.max(0,w(all)-w(local))+'%"></span></span>';
  }
  function storageSummaryLine(sum){
    if(!sum)return '';
    const cap=capacityOf(sum),used=sum.volume_used_bytes||sum.repository_bytes||0;
    const source=sum.capacity_source==='settings'?t('系统设置','system settings'):t('默认','default');
    const parts=t('仓库数据 '+M.bytes(sum.repository_bytes)+'（Git '+M.bytes(sum.git_bytes)+' · 索引 '+M.bytes(sum.index_bytes)+' · 待删除 '+M.bytes((sum.git_pending_bytes||0)+(sum.index_pending_bytes||0))+'）','Repository data '+M.bytes(sum.repository_bytes)+' (Git '+M.bytes(sum.git_bytes)+' · indexes '+M.bytes(sum.index_bytes)+' · awaiting removal '+M.bytes((sum.git_pending_bytes||0)+(sum.index_pending_bytes||0))+')');
    const note=t('已用为共享存储实际已用，另含日志、临时文件、退役目录等，因此大于仓库数据合计。','Used is the shared volume\'s actual use, which also holds logs, temporary files and retired directories, so it exceeds the repository data total.');
    return '<div class="field mb-3 flex flex-wrap items-baseline gap-x-6 gap-y-1 px-5 py-3"><span class="type-fig">'+t('存储','Storage')+'</span><span class="font-mono text-[13px]" title="'+esc(note)+'">'+M.bytes(used)+' / '+M.bytes(cap)+'</span><span class="text-[12.5px] text-muted">'+t('剩余 ','remaining ')+M.bytes(Math.max(0,cap-used))+' · '+t('容量来源：','capacity: ')+source+'</span><span class="text-[12.5px] text-muted">'+esc(parts)+'</span></div>';
  }
  function mini(pct){return pct===null?'':'<span class="ml-2 inline-block h-[3px] w-12 overflow-hidden rounded-full bg-ink/[0.08] align-middle"><span class="block h-full rounded-full bg-ink/70" style="width:'+Math.min(100,Math.max(0,pct))+'%"></span></span>';}
  function instanceRow(m,obs,stale,sum,allBytes){
    const v=(obs&&obs.payload)||{},r=v.resources||{},open=expanded.has(m.id);
    const cpu=Number.isFinite(r.process_cpu_percent)&&r.cpu_limit>0?r.process_cpu_percent/r.cpu_limit:null;
    const mem=Number.isFinite(r.memory_used_bytes)&&r.memory_limit_bytes>0?r.memory_used_bytes/r.memory_limit_bytes*100:null;
    const buckets=cluster?Object.values(cluster.bucket_owners||{}).filter(o=>o===m.id).length:null;
    const mine=reposOf(m),disk=mine?mine.reduce((n,x)=>n+bytesOf(x),0):null;
    const cap=capacityOf(sum),all=allBytes===null?disk:allBytes;
    const storageTip=disk===null?'':t('本实例负责的仓库 '+M.bytes(disk)+'（'+percent(disk/cap*100)+'）\n全部实例 '+M.bytes(all)+'（'+percent(all/cap*100)+'）\n总容量 '+M.bytes(cap)+'（'+(sum&&sum.capacity_source==='settings'?'系统设置':'默认')+'）\n剩余 '+M.bytes(Math.max(0,cap-all))+'\n只统计各实例负责的已登记仓库（Git 与索引），不含日志与临时文件','Repositories this instance owns '+M.bytes(disk)+' ('+percent(disk/cap*100)+')\nAll instances '+M.bytes(all)+' ('+percent(all/cap*100)+')\nCapacity '+M.bytes(cap)+' ('+(sum&&sum.capacity_source==='settings'?'system settings':'default')+')\nRemaining '+M.bytes(Math.max(0,cap-all))+'\nCounts the registered repositories each instance owns (Git and indexes), not logs or temporary files');
    const memNote=r.memory_source==='process'?t('（仅主进程，不含子进程）',' (service process only, not its child processes)'):'';
    const role=!cluster?t('实例','Instance'):cluster.leader===m.id?t('领导者','Leader'):t('成员','Member');
    const state=stale?'<span class="inline-flex items-center gap-1.5 text-danger"><span class="dot"></span>'+t('心跳过期','Stale')+'</span>':'<span class="inline-flex items-center gap-1.5 text-ok"><span class="dot"></span>'+t('健康','Healthy')+'</span>';
    const errors=Number(v.errors_60m||0);
    const td=(html,cls='')=>'<td class="px-3 py-3 align-middle '+cls+'">'+html+'</td>';
    return '<tr data-instance="'+esc(m.id)+'" data-toggle class="cursor-pointer border-t rule hover:bg-ink/[0.02]">'+
      td('<span class="inline-block text-muted transition-transform '+(open?'rotate-90':'')+'">'+A.ICON.chevron.replace('h-3.5 w-3.5','h-3 w-3 -rotate-90')+'</span>','w-6 pr-0')+
      td('<button type="button" data-copy="'+esc(m.id)+'" title="'+esc(m.id)+t('（点击复制）',' (click to copy)')+'" class="font-mono text-[13px] hover:underline">'+esc(shortID(m.id))+'</button>'+(m.canary?'<span class="ml-2 type-fig">'+t('小流量','canary')+'</span>':''))+
      td('<span class="text-[13px]">'+role+'</span>')+td('<span class="text-[12.5px]">'+state+'</span>')+
      td(buckets===null?'-':buckets,'text-right font-mono text-[13px]')+td(mine?mine.length:'-','text-right font-mono text-[13px]')+td(disk===null?'-':'<span class="font-mono text-[13px]" title="'+esc(storageTip)+'">'+percent(disk/cap*100)+'</span>'+storageBar(disk,all,cap))+
      td('<span class="font-mono text-[13px]">'+percent(cpu)+'</span>'+mini(cpu))+td('<span class="font-mono text-[13px]" title="'+esc(Number.isFinite(r.memory_used_bytes)?M.bytes(r.memory_used_bytes)+' / '+M.bytes(r.memory_limit_bytes||0)+memNote:'')+'">'+percent(mem)+(memNote?'*':'')+'</span>'+mini(mem))+
      td(v.requests_60m===undefined?'-':Number(v.requests_60m||0).toLocaleString(),'text-right font-mono text-[13px]')+td(v.errors_60m===undefined?'-':errors.toLocaleString(),'text-right font-mono text-[13px]'+(errors?' text-warn':''))+
      td(esc(ago(obs?obs.observed_at:m.renewed_at)),'text-right text-[12.5px] text-muted whitespace-nowrap')+'</tr>'+
      (open?'<tr data-detail="'+esc(m.id)+'"><td colspan="12" class="bg-ink/[0.015] px-5 pb-5 pt-3">'+instanceDetail(m,v)+'</td></tr>':'');
  }
  function instanceDetail(m,v){
    const s=v.storage,gc=v.index_collection;
    const used=s?s.total_bytes-s.available_bytes:null;
    const disk=s?'<span class="type-fig">'+(s.network===1?t('网络磁盘','network disk'):t('本地磁盘','local disk'))+'</span> <span class="font-mono text-[12.5px]">'+M.bytes(used)+' / '+M.bytes(s.total_bytes)+'</span><span class="text-[12.5px] text-muted"> · '+t('可用 ','available ')+M.bytes(s.available_bytes)+'</span>':'';
    const legend='<div class="mt-3 flex flex-wrap items-center gap-x-4 gap-y-1 text-[12px] text-muted">'+[['ok','text-ink/80'],['partial','text-warn'],['blocked','text-warn'],['failed','text-danger'],['unknown','text-muted/50']].map(([k,c])=>'<span class="inline-flex items-center gap-1.5"><span class="dot '+c+'"></span>'+t(HEALTH[k].zh,HEALTH[k].en)+'</span>').join('')+'<span data-scale></span><span>'+t('悬停查看，点击固定','Hover to see, click to pin')+'</span></div>';
    let body;
    if(!cluster&&!singleHost)body='<p class="mt-3 text-[13px] text-muted">'+t('读取协调状态中…','Loading coordination state…')+'</p>';
    else if(cluster&&!Object.values(cluster.bucket_owners||{}).includes(m.id))body='<p class="mt-3 text-[13px] text-muted">'+t('这个实例不持有桶：它回答查询，不负责同步和建索引。','This instance holds no buckets: it answers queries and does not sync or index.')+'</p>';
    else if(!catalogRows)body='<p class="mt-3 text-[13px] text-muted">'+t('读取仓库列表中…','Loading repositories…')+'</p>';
    else if(!reposOf(m).length)body='<p class="mt-3 text-[13px] text-muted">'+t('这些桶里还没有仓库','No repositories in these buckets yet')+'</p>';
    else body=legend+'<div data-field="'+esc(m.id)+'" class="mt-3"></div>';
    return '<div class="flex flex-wrap items-baseline gap-x-6 gap-y-1">'+disk+'</div>'+collectionLine(gc)+body;
  }
  // The bubble for one repository of the dot field.
  function repoBubble(r,m,dots,pinned){
    const h=indexHealth(r.name),tone={ok:'text-ok',partial:'text-warn',blocked:'text-warn',failed:'text-danger',unknown:'text-muted'}[h.state];
    const link=(href,label,main)=>'<a href="'+esc(href)+'" class="rounded-control px-2.5 py-1.5 text-[12.5px] '+(main?'bg-ink text-paper hover:opacity-90':'bg-ink/[0.06] hover:bg-ink/[0.1]')+'">'+label+'</a>';
    const enc=encodeURIComponent(r.name);
    return '<p class="break-all font-mono text-[13.5px] font-medium">'+esc(r.name)+'</p>'+
      '<dl class="mt-2.5 grid grid-cols-[76px_1fr] gap-x-3 gap-y-1">'+
        '<dt class="text-muted">'+t('磁盘','Disk')+'</dt><dd>'+(bytesOf(r)?M.bytes(bytesOf(r)):t('待统计','pending'))+t(' · 占 '+dots+' 点',' · '+dots+' dots')+'</dd>'+
        '<dt class="text-muted">'+t('索引','Index')+'</dt><dd class="'+tone+'"><span class="dot"></span> '+esc(h.text)+'</dd>'+
        '<dt class="text-muted">'+t('版本','Versions')+'</dt><dd>'+t((r.version_count||0)+' 个版本',(r.version_count||0)+' versions')+(r.index_mode==='monorepo'?' · Monorepo':'')+' · '+(r.public_read?t('公开','public'):t('非公开','not public'))+'</dd>'+
        '<dt class="text-muted">'+t('桶 · 实例','Bucket · instance')+'</dt><dd class="font-mono">'+esc(bucketOf(r))+' · '+esc(shortID(m.id))+'</dd>'+
      '</dl>'+
      '<div class="mt-3 flex flex-wrap gap-1.5">'+link('/sourcegraph/repo?repo='+enc,t('打开仓库 →','Open repository →'),true)+link('/sourcegraph/repo?repo='+enc+'&tab=jobs',t('任务','Jobs'))+link('/sourcegraph/?repo='+enc,t('搜索','Search'))+'<button type="button" data-copy-repo class="rounded-control bg-ink/[0.06] px-2.5 py-1.5 text-[12.5px] hover:bg-ink/[0.1]">'+t('复制名称','Copy name')+'</button></div>'+
      '<p class="mt-2.5 text-[11.5px] text-muted">'+(pinned?t('已固定 · 点击空白处或按 Esc 关闭','Pinned · click elsewhere or press Esc to close'):t('点击固定，可以使用上面的链接','Click to pin and use the links'))+'</p>';
  }
  function mountFields(){
    document.querySelectorAll('#inst [data-field]').forEach(host=>{
      // A single-host site has no coordination members: the row's instance holds everything.
      const m=((cluster&&cluster.members)||[]).find(x=>x.id===host.dataset.field)||(singleHost?{id:host.dataset.field}:null);if(!m)return;
      const items=reposOf(m).map(r=>({key:r.name,bytes:bytesOf(r),health:indexHealth(r.name).state,html:(dots,pinned)=>repoBubble(r,m,dots,pinned)}));
      const scale=host.parentElement.querySelector('[data-scale]');
      RepoField.mount(host,items,{rows:16,focusKey:RepoField.Bubble.pinned(),onScale:u=>{if(scale)scale.textContent=t('· 1 点约 '+M.bytes(u)+'（平均），大仓库逐段压缩，至少 1 点','· 1 dot ≈ '+M.bytes(u)+' on average; large repositories compressed, at least 1 dot');},onPin:name=>{const b=document.querySelector('[data-copy-repo]');if(b)b.onclick=()=>A.copy(name,t('已复制仓库名','Repository name copied'));}});
    });
  }
  // Index health over the last day: green when every index attempt succeeded
  // (or none was needed), yellow when some failed, red when all failed or the
  // repository has no index. Index and prepare jobs both count.
  const HEALTH={ok:{color:'rgba(46,160,90,.55)',zh:'近 1 天建索引成功',en:'Indexed in the last day'},partial:{color:'oklch(var(--warn) / .6)',zh:'近 1 天偶有失败',en:'Some failures in the last day'},failed:{color:'rgba(214,64,52,.6)',zh:'近 1 天无法建索引',en:'Could not index in the last day'},blocked:{color:'oklch(var(--warn) / .6)',zh:'无法访问仓库',en:'No repository access'},unknown:{color:'rgba(120,120,120,.18)',zh:'读取中',en:'Loading'}};
  function indexHealth(name){
    const r=(repos||[]).find(x=>x.name===name);
    if(!r)return {state:'unknown',text:t('任务状态读取中','loading job state')};
    const since=Date.now()-86400000,builds={index:true,prepare:true},seen=new Set();
    let ok=0,bad=0;
    for(const j of r.jobs||[]){if(!builds[j.kind]||j.content_only||Date.parse(j.updated_at)<since)continue;seen.add(j.job_id);if(j.state==='succeeded')ok++;else if(j.state==='failed')bad++;}
    for(const f of r.job_failures||[]){if(builds[f.kind]&&Date.parse(f.time)>=since&&!seen.has(f.job_id)){seen.add(f.job_id);bad++;}}
    const indexed=R.versions(r).length>0||Object.values(r.scopes||{}).some(sc=>(sc.versions||[]).some(R.indexed));
    let state=bad&&!ok?'failed':bad?'partial':indexed?'ok':'failed';
    // Not indexed because the repository cannot be fetched (access, credentials, code host): a warning, not a service failure.
    const check=R.latestCheck(r), lastSync=(r.job_failures||[]).filter(f=>f.kind==='sync').sort((a,b)=>Date.parse(b.time)-Date.parse(a.time))[0];
    if(state==='failed'&&!indexed&&((check&&API.isAccess(check.error))||(!check&&lastSync&&API.isAccess(lastSync.code))))state='blocked';
    const text=ok||bad?t('近 1 天建索引成功 '+ok+' 次，失败 '+bad+' 次','last day: '+ok+' succeeded, '+bad+' failed'):indexed?t('近 1 天无需重建索引','no index builds needed in the last day'):t('还没有可用索引','no usable index yet');
    return {state,text};
  }
  function renderInstances(){
    const obs=(instances&&instances.instances)||[];
    const now=instances?Date.parse(instances.sampled_at):Date.now();
    // Live instances only: every process start is a member, and records of
    // ended starts stay ~10 minutes before the leader removes them.
    const all=cluster?(cluster.members||[]).filter(m=>!m.left):[];
    const members=all.filter(m=>now-Date.parse(m.renewed_at)<=180000);
    const ended=all.filter(m=>now-Date.parse(m.renewed_at)>180000).sort((a,b)=>Date.parse(b.renewed_at)-Date.parse(a.renewed_at));
    expiredMembers=ended.length;
    const stale=o=>!o||now-Date.parse(o.observed_at)>180000;
    let rows=members.map(m=>({m,o:obs.find(o=>o.instance_id===m.id)}));
    if(!rows.length)rows=obs.map(o=>({m:{id:o.instance_id},o}));
    if(!rows.length&&data)rows=[{m:{id:data.instance_id},o:{instance_id:data.instance_id,observed_at:data.sampled_at,payload:{storage:data.storage,resources:data.resources,index_collection:data.index_collection}}}];
    if(!rows.length){$('#inst').innerHTML='';$('#inst-sum').textContent='';return;}
    rows.sort((a,b)=>(cluster&&b.m.id===cluster.leader)-(cluster&&a.m.id===cluster.leader)||String(a.m.id).localeCompare(String(b.m.id)));
    const bad=rows.filter(r=>stale(r.o)).length;
    const mode=cluster?(cluster.mode==='multi'?t('多实例模式','multi-instance mode'):t('单实例模式','single-instance mode')):'';
    $('#inst-sum').textContent=t('当前运行 '+rows.length+' 个实例'+(mode?'，'+mode:'')+(bad?'；'+bad+' 个心跳过期':'')+(expiredMembers?'；'+expiredMembers+' 条已结束的实例记录见列表末尾':'')+'。点击实例查看它负责的仓库',rows.length+' instance'+(rows.length>1?'s':'')+' running'+(mode?', '+mode:'')+(bad?'; '+bad+' stale':'')+(expiredMembers?'; '+expiredMembers+' ended instance records at the end of the list':'')+'. Click an instance to see its repositories');
    const th=(zh,en,cls='')=>'<th class="px-3 pb-2 pt-1 text-left font-mono text-[11px] font-normal text-muted '+cls+'">'+t(zh,en)+'</th>';
    const sum=storageSummary(obs);
    const allBytes=catalogRows?catalogRows.filter(r=>!r.deleted).reduce((n,x)=>n+bytesOf(x),0):(sum?sum.repository_bytes:null);
    $('#inst').innerHTML=storageSummaryLine(sum)+'<div class="field overflow-x-auto px-2 pb-1 pt-2"><table class="w-full min-w-[860px] border-collapse"><thead><tr>'+th('','','w-6')+th('实例','Instance')+th('角色','Role')+th('状态','State')+th('桶','Buckets','text-right')+th('仓库','Repos','text-right')+th('存储使用','Storage')+th('CPU','CPU')+th('内存','Memory')+th('查询 · 1 小时','Queries · 1h','text-right')+th('失败','Failed','text-right')+th('心跳','Heartbeat','text-right')+'</tr></thead><tbody>'+rows.map(r=>instanceRow(r.m,r.o,stale(r.o),sum,allBytes)).join('')+'</tbody></table></div>'+endedList(ended);
    mountFields();
    const more=$('#inst [data-ended-more]');if(more)more.onclick=()=>{showAllEnded=!showAllEnded;renderInstances();};
    $('#inst').querySelectorAll('[data-copy]').forEach(b=>b.onclick=e=>{e.stopPropagation();A.copy(b.dataset.copy,t('已复制实例名','Instance name copied'));});
    $('#inst').querySelectorAll('[data-toggle]').forEach(el=>el.onclick=()=>{const id=el.dataset.instance;RepoField.Bubble.close();if(expanded.has(id))expanded.delete(id);else{expanded.add(id);if(!catalogRows)loadCatalog();}renderInstances();});
  }
  // Ended instances (one record per process start; removed after about 10
  // minutes): merged at the end, the 3 most recent shown, the rest collapsed.
  function endedList(ended){
    if(!ended.length)return '';
    const shown=showAllEnded?ended:ended.slice(0,3);
    const row=m=>'<li class="flex flex-wrap items-baseline gap-x-4 gap-y-0.5 py-2'+'"><span class="font-mono text-[12.5px]" title="'+esc(m.id)+'">'+esc(shortID(m.id))+'</span><span class="min-w-0 truncate text-[12.5px] text-muted">'+esc(m.pod||'')+'</span>'+(m.revision?'<span class="font-mono text-[12px] text-muted">'+esc(String(m.revision).slice(0,7))+'</span>':'')+'<span class="ml-auto text-[12.5px] text-muted">'+t('最后心跳 ','last heartbeat ')+esc(ago(m.renewed_at))+'</span></li>';
    return '<div class="field px-5 py-3"><p class="text-[13px] text-muted">'+t('已结束的实例 '+ended.length+' 条（进程退出或启动失败，约 10 分钟后自动清理）','Ended instances: '+ended.length+' (exited or failed to start; removed after about 10 minutes)')+'</p>'+
      '<ul class="mt-1 divide-y rule">'+shown.map(row).join('')+'</ul>'+
      (ended.length>3?'<button type="button" data-ended-more class="mt-1 text-[12.5px] text-muted underline underline-offset-2 hover:text-ink">'+(showAllEnded?t('收起','Show fewer'):t('展开其余 '+(ended.length-3)+' 条','Show '+(ended.length-3)+' more'))+'</button>':'')+'</div>';
  }
  async function loadCatalog(){try{catalogRows=await API.catalog();renderInstances();}catch(_){}}

  function timing(j){
    const created=Date.parse(j.created_at),updated=Date.parse(j.updated_at);
    if(j.state==='running')return t('已运行 ','running ')+span(Date.now()-created);
    if(j.state==='queued')return t('已等待 ','waiting ')+span(Date.now()-created);
    return t('用时 ','took ')+span(updated-created);
  }
  function renderQueue(){
    const jobs=allJobs();
    if(!jobs){$('#queue-sum').textContent=queueBusy?t('读取中','loading'):'';$('#jobs').innerHTML=queueError?'<p class="px-3 py-3 text-[13px] text-danger">'+esc(queueError)+'</p>':'';return;}
    const running=jobs.filter(j=>j.state==='running').length,queued=jobs.filter(j=>j.state==='queued').length;
    $('#queue-sum').textContent=t(running+' 个运行中，'+queued+' 个排队',running+' running, '+queued+' queued');
    // Active jobs are the queue; finished ones are recent history, newest first.
    const active=jobs.filter(j=>j.state==='running'||j.state==='queued').sort((a,b)=>(ORDER[a.state]??9)-(ORDER[b.state]??9)||Date.parse(a.created_at)-Date.parse(b.created_at));
    const done=jobs.filter(j=>j.state!=='running'&&j.state!=='queued').sort((a,b)=>Date.parse(b.updated_at)-Date.parse(a.updated_at)),shown=done.slice(0,queueShown),rest=done.length-shown.length;
    const heading=(zh,en)=>'<p class="type-fig px-3 pb-1 pt-4">'+t(zh,en)+'</p>';
    $('#jobs').innerHTML=(queueError?'<p class="px-3 py-3 text-[13px] text-danger">'+esc(queueError)+'</p>':'')+
      heading('进行中','In progress')+(active.length?active.map(jobRow).join(''):'<p class="px-3 py-3 text-[14px] text-muted">'+t('没有运行中或排队的任务','No running or queued jobs')+'</p>')+
      heading('最近完成','Recently finished')+(done.length?shown.map(jobRow).join(''):'<p class="px-3 py-3 text-[14px] text-muted">'+t('没有任务','No jobs')+'</p>')+
      (rest>0?'<button id="queue-more" type="button" class="mt-2 rounded-control px-3 py-2 text-[13.5px] text-muted hover:bg-sand hover:text-ink">'+t('查看更多（还有 '+rest+' 个）','Show more ('+rest+' more)')+'</button>':'');
    const more=$('#queue-more');if(more)more.onclick=()=>{queueShown+=QUEUE_PAGE;renderQueue();};
  }
  function jobRow(j){
    const k=j.content_only?(j.origin==='reader'?['下载内容 · 普通读者','Download contents · reader']:['下载内容','Download contents']):KIND[j.kind]||[j.kind,j.kind];
    return '<a href="/sourcegraph/repo?repo='+encodeURIComponent(j.repo)+'&tab=jobs" class="row-hover flex items-baseline gap-x-3 rounded-control px-3 py-3 text-[14px] sm:gap-x-6">'+
        '<span class="w-16 shrink-0 sm:w-24">'+A.status(j.state==='failed'&&API.isAccess(j.error)?'blocked':j.state)+'</span>'+
        '<span class="min-w-0 flex-1 truncate"><span class="font-mono text-[13.5px]">'+esc(j.repo)+'</span><span class="ml-2 text-muted">'+t(k[0],k[1])+'</span>'+(j.error?'<span class="text-muted/50"> · </span><span class="'+API.tone(j.error)+'">'+esc(API.jobError(j))+'</span>':'')+'</span>'+
        '<span class="flex shrink-0 items-baseline gap-6"><span class="hidden text-[13px] text-muted sm:inline">'+timing(j)+'</span><span class="w-12 text-right font-mono text-[12px] text-muted">'+esc(A.clock(j.state==='running'||j.state==='queued'?j.created_at:j.updated_at).slice(-5))+'</span></span></a>';
  }

  async function load(){try{data=await API.request('/api/admin/v1/statistics?window='+minutes);$('#load-error').textContent='';render();}catch(e){$('#load-error').textContent=M.error(e);throw e;}}
  // Jobs live on each repository record; read up to 100 of them, three at a time.
  async function loadQueue(){
    if(queueBusy)return;queueBusy=true;controller=new AbortController();renderQueue();
    try{
      const catalog=(await API.catalog(controller.signal)).filter(r=>!r.deleted).slice(0,100),out=[],errors=[];let next=0;
      await Promise.all(Array.from({length:Math.min(3,catalog.length)},async()=>{while(next<catalog.length&&!controller.signal.aborted){const r=catalog[next++];try{out.push(await API.repo(r.name,controller.signal));}catch(e){if(e.name!=='AbortError')errors.push(r.name);}}}));
      if(!controller.signal.aborted){repos=out;queueError=errors.length?t(errors.length+' 个仓库暂时读不到任务',errors.length+' repositories could not be read'):'';}
    }catch(e){if(e.name!=='AbortError')queueError=M.error(e);}finally{queueBusy=false;controller=null;render();}
  }
  let instancesBusy=false;
  async function loadInstances(){if(instancesBusy)return;instancesBusy=true;try{const [obs,state]=await Promise.all([API.request('/api/admin/v1/instances').catch(()=>null),API.request('/api/admin/v1/cluster').catch(()=>null)]);if(obs)instances=obs;cluster=state&&state.members?state:null;singleHost=!!state&&state.mode==='single-host';catalogRows=await API.catalog().catch(()=>catalogRows);renderInstances();}catch(_){}finally{instancesBusy=false;}}
  const poller=M.poll(load,30000,40), queuePoller=M.poll(loadQueue,60000,20), instancePoller=M.poll(loadInstances,60000,20);
  document.addEventListener('visibilitychange',()=>{if(document.hidden&&controller)controller.abort();});
  document.addEventListener('langchange',render);
  document.addEventListener('app:auth',()=>{$('#query-errors-link').classList.toggle('hidden',!App.canManage());});
  App.ready.then(()=>{render();poller.refresh();queuePoller.refresh();instancePoller.refresh();});
})();
