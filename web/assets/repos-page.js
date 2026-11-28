(function () {
  'use strict';
  const A=App,M=Management,R=A.Repo,t=A.t,esc=A.esc,$=s=>document.querySelector(s);
  let rows=[], loaded=false,last='', submitting=false;
  const details=new Map(), keys=M.operationKeys();
  const branchInput=BranchInput.mount($('#f-branches'),{defaultBranch:true,onChange:()=>{$('#form-error').textContent='';}});
  const pathInput=PathInput.mount($('#f-paths'),{onChange:()=>{$('#form-error').textContent='';}});
  // Suggestions: tags on the repositories the person manages.
  const tagInput=TagInput.mount($('#f-tags'),{suggest:()=>rows.filter(r=>managedByMe(r)).flatMap(r=>r.tags||[]),onChange:()=>{$('#form-error').textContent='';}});
  $('#f-index-mode').onchange=()=>{$('#f-paths-wrap').classList.toggle('hidden',$('#f-index-mode').value!=='monorepo');$('#form-error').textContent='';};
  // The interval list, ending with "manual only".
  function renderSyncInterval(){
    const input=$('#f-sync-interval'),prev=input.value;
    $('#f-sync-interval-label').textContent=t('同步间隔','Sync interval');
    input.innerHTML=M.syncIntervalOptions(prev||M.DEFAULT_SYNC_INTERVAL_MINUTES,A.canManage());
  }
  $('#f-git-timeout').innerHTML=M.gitTimeoutOptions(0);
  // Filter choices (range, manager, sort, deleted) persist in localStorage and
  // apply whenever the page opens without its own filter parameters.
  const FILTER_KEY='sg-repos-filters',FILTER_PARAMS=['scope','tags','visibility','manager','sort','deleted','size'];
  let initial=new URLSearchParams(location.search);
  if(!FILTER_PARAMS.concat('q').some(k=>initial.has(k))){
    let saved='';try{saved=localStorage.getItem(FILTER_KEY)||'';}catch(_){}
    const restored=new URLSearchParams(saved);
    for(const k of [...restored.keys()])if(!FILTER_PARAMS.includes(k))restored.delete(k);
    if(restored.size){for(const [k,v] of initial)restored.set(k,v);initial=restored;history.replaceState(null,'',location.pathname+'?'+initial+location.hash);}
  }
  $('#filter').value=initial.get('q')||''; $('#show-deleted').checked=initial.get('deleted')==='1';
  let managerChoice=initial.get('manager')||'', sortChoice=initial.get('sort')==='disk'?'disk':'';
  // Range (several choices, for signed-in people): repositories I manage (the
  // default), other public ones, other non-public ones. Older links with
  // visibility=private open on "not public".
  const SCOPES=[['mine','我管理的','Managed by me'],['public','其他公开的','Other public'],['private','不公开的','Not public']];
  let scopeChoice=(initial.get('scope')||'').split(',').filter(k=>SCOPES.some(x=>x[0]===k));
  if(!scopeChoice.length)scopeChoice=initial.get('visibility')==='private'?['private']:['mine'];
  // Tags (several choices): none chosen shows all; several match any of them.
  let tagChoice=(initial.get('tags')||'').split(',').map(s=>s.trim()).filter(Boolean);
  function matchesTags(r){
    if(!tagChoice.length)return true;
    const want=tagChoice.map(x=>x.toLowerCase());
    return (r.tags||[]).some(x=>want.includes(x.toLowerCase()));
  }
  function renderTags(){
    const seen=new Map();
    for(const r of rows)if(!r.deleted)for(const tag of r.tags||[])if(!seen.has(tag.toLowerCase()))seen.set(tag.toLowerCase(),tag);
    for(const tag of tagChoice)if(!seen.has(tag.toLowerCase()))seen.set(tag.toLowerCase(),tag);
    const all=[...seen.values()].sort((a,b)=>a.localeCompare(b));
    $('#tag-filter').classList.toggle('hidden',!all.length);
    $('#tag-label').innerHTML='<span class="truncate">'+esc(tagChoice.length?tagChoice.join(t('、',', ')):t('全部标签','All tags'))+'</span>'+A.ICON.chevron;
    const chosen=new Set(tagChoice.map(x=>x.toLowerCase()));
    $('#tag-menu').innerHTML=(tagChoice.length?'<button type="button" data-clear-tags class="block w-full rounded-control px-2 py-1.5 text-left text-muted hover:bg-sand">'+esc(t('清除，显示全部','Clear (show all)'))+'</button>':'')+all.map(tag=>'<label class="flex cursor-pointer items-center gap-2 rounded-control px-2 py-1.5 hover:bg-sand"><input type="checkbox" data-tag-option="'+esc(tag)+'" class="accent-current"'+(chosen.has(tag.toLowerCase())?' checked':'')+'><span class="truncate">'+esc(tag)+'</span></label>').join('');
    $('#tag-menu').querySelectorAll('[data-tag-option]').forEach(c=>c.onchange=()=>{tagChoice=[...$('#tag-menu').querySelectorAll('[data-tag-option]:checked')].map(x=>x.dataset.tagOption);filter();});
    const clear=$('#tag-menu [data-clear-tags]');if(clear)clear.onclick=()=>{tagChoice=[];filter();};
  }
  // Pages of PAGE_SIZES[0] by default; the size is remembered with the filters, the page number is not.
  const PAGE_SIZES=[20,50,100];
  let pageSize=PAGE_SIZES.includes(+initial.get('size'))?+initial.get('size'):PAGE_SIZES[0],page=Math.max(1,parseInt(initial.get('page')||'1',10)||1);
  function managedByMe(r){const me=A.user();return !!(me&&Array.isArray(r.managers)&&r.managers.some(p=>p&&p.id===me.id))||(!!me&&r.created_by===me.id);}
  // Signed out, only public repositories are listed and the range filter is hidden.
  function matchesVisibility(r){
    if(!A.user())return true;
    const kind=managedByMe(r)?'mine':A.isPublic(r)?'public':'private';
    return scopeChoice.includes(kind);
  }
  function renderVisibility(){
    $('#scope-filter').classList.toggle('hidden',!A.user());
    const names=SCOPES.filter(x=>scopeChoice.includes(x[0])).map(x=>t(x[1],x[2]));
    $('#scope-label').innerHTML='<span class="truncate">'+esc(names.length===SCOPES.length?t('全部','All'):names.join(t('、',', ')))+'</span>'+A.ICON.chevron;
    $('#scope-menu').innerHTML=SCOPES.map(x=>'<label class="flex cursor-pointer items-center gap-2 rounded-control px-2 py-1.5 hover:bg-sand"><input type="checkbox" data-scope="'+x[0]+'" class="accent-current"'+(scopeChoice.includes(x[0])?' checked':'')+'><span>'+esc(t(x[1],x[2]))+'</span></label>').join('');
    // At least one range stays chosen.
    $('#scope-menu').querySelectorAll('[data-scope]').forEach(c=>c.onchange=()=>{
      const next=[...$('#scope-menu').querySelectorAll('[data-scope]:checked')].map(x=>x.dataset.scope);
      if(!next.length){c.checked=true;return;}
      scopeChoice=next;filter();
    });
  }
  // Managers come with the catalog for signed-in callers only; the filter is hidden otherwise.
  function managerKey(p){return p.id||p.email||p.name||'';}
  function managerName(p){return p.name||p.email||p.id;}
  // Manager filter: people who manage repositories, most repositories first; up to 10
  // shown, typing searches names and emails. Not selected by default.
  let people=new Map();
  function renderControls(){
    people=new Map();
    for(const r of rows)if(!r.deleted)for(const p of r.managers||[]){const k=managerKey(p);if(k)people.set(k,{p,n:(people.get(k)?.n||0)+1});}
    const show=!!A.user()&&rows.some(r=>Array.isArray(r.managers));
    $('#manager-filter-wrap').classList.toggle('hidden',!show);
    if(managerChoice&&rows.length&&!people.has(managerChoice))managerChoice='';
    if(document.activeElement!==$('#manager-filter'))$('#manager-filter').value=managerChoice&&people.has(managerChoice)?managerName(people.get(managerChoice).p):'';
    $('#sort').innerHTML='<option value="">'+esc(t('默认排序','Default order'))+'</option><option value="disk">'+esc(t('按占用空间排序','Sort by disk usage'))+'</option>';
    $('#sort').value=sortChoice;
  }
  function matchesManager(r){
    if(!managerChoice||!Array.isArray(r.managers))return true;
    return r.managers.some(p=>managerKey(p)===managerChoice);
  }
  function managerOptions(open){
    const box=$('#manager-options'), input=$('#manager-filter');
    input.setAttribute('aria-expanded',String(open));box.classList.toggle('hidden',!open);
    if(!open)return;
    const q=input.value.trim().toLowerCase(), chosen=managerChoice&&people.get(managerChoice);
    const list=[...people.values()].filter(x=>!q||(chosen&&q===managerName(chosen.p).toLowerCase())||managerName(x.p).toLowerCase().includes(q)||(x.p.email||'').toLowerCase().includes(q))
      .sort((a,b)=>b.n-a.n||managerName(a.p).localeCompare(managerName(b.p))).slice(0,10);
    box.innerHTML=(managerChoice?'<li role="option" data-manager="" class="cursor-pointer rounded-control px-2 py-1.5 text-muted hover:bg-sand">'+esc(t('全部管理员','All managers'))+'</li>':'')+
      list.map(x=>'<li role="option" aria-selected="'+(managerKey(x.p)===managerChoice)+'" data-manager="'+esc(managerKey(x.p))+'" title="'+esc(x.p.email||'')+'" class="flex cursor-pointer items-baseline gap-2 rounded-control px-2 py-1.5 hover:bg-sand"><span class="truncate">'+esc(managerName(x.p))+'</span><span class="ml-auto shrink-0 text-[12px] text-muted">'+x.n+'</span></li>').join('')+
      (list.length?'':'<li class="px-2 py-1.5 text-muted">'+esc(t('没有匹配的管理员','No matching managers'))+'</li>');
    box.querySelectorAll('[data-manager]').forEach(li=>li.onmousedown=e=>{e.preventDefault();managerChoice=li.dataset.manager;input.value=managerChoice?managerName(people.get(managerChoice).p):'';input.blur();filter();});
  }
  function diskBytes(r){const u=(details.get(r.name)||r).disk_usage;return u&&Number.isFinite(u.bytes)?u.bytes:-1;}

  const KIND={sync:['同步','Sync'],index:['建索引','Index'],prepare:['更新索引','Prepare']};
  // Errors on cards: one truncated line with a short type; hover shows the full
  // message, a click opens the details.
  const errorDetails=new Map();let errorSeq=0;
  function shortError(text){const first=String(text).split(/[。；;：，]|[:,.](?=\s|$)/)[0].trim();return first.length>2?first:String(text);}
  // Red while the failure is the latest result; amber once a later task succeeded.
  function errorLine(title,code,full,at,repo,superseded){
    const id='e'+(++errorSeq);errorDetails.set(id,{title,code,full,at,repo});
    return '<button type="button" data-error-id="'+id+'" title="'+esc(full)+'" class="relative z-10 block max-w-full truncate text-left hover:underline '+(superseded?'text-warn':'text-danger')+'">'+esc(title)+' · '+esc(shortError(full))+'</button>';
  }
  function showError(id){
    const e=errorDetails.get(id);if(!e)return;
    let d=$('#error-dialog');
    if(!d){d=document.createElement('dialog');d.id='error-dialog';d.className='lift w-[min(92vw,520px)] rounded-float bg-card p-6 text-ink backdrop:bg-ink/30';document.body.appendChild(d);d.onclick=ev=>{if(ev.target===d)d.close();};}
    const text=e.code&&e.full.endsWith(' · '+e.code)?e.full.slice(0,-(e.code.length+3)):e.full;
    d.innerHTML='<h2 class="font-display text-[20px] font-medium">'+esc(e.title)+'</h2>'+
      '<p class="mt-1 font-mono text-[12px] text-muted">'+esc(e.repo)+(e.at?' · '+esc(A.clock(e.at)):'')+'</p>'+
      '<p class="mt-4 whitespace-pre-wrap break-words text-[14px] leading-relaxed">'+esc(text)+'</p>'+
      (e.code?'<p class="mt-3 text-[12.5px] text-muted">'+t('错误码 ','Code ')+'<code class="font-mono text-ink">'+esc(e.code)+'</code></p>':'')+
      '<div class="mt-6 flex justify-end gap-2"><a href="/sourcegraph/repo?repo='+encodeURIComponent(e.repo)+'&tab=jobs" class="rounded-control px-3 py-2 text-[14px] hover:bg-sand">'+t('查看任务','View jobs')+'</a><button type="button" data-close class="rounded-control bg-ink px-3 py-2 text-[14px] text-paper">'+t('关闭','Close')+'</button></div>';
    d.querySelector('[data-close]').onclick=()=>d.close();
    d.showModal();
  }
  document.addEventListener('click',ev=>{const b=ev.target.closest&&ev.target.closest('[data-error-id]');if(b){ev.preventDefault();ev.stopPropagation();showError(b.dataset.errorId);}},true);
  function jobLine(job,repo,superseded){
    if(!job)return '';
    const k=KIND[job.kind]||[job.kind,job.kind], at='<span class="font-mono text-[12px]">'+esc(A.clock(job.updated_at||job.created_at))+'</span>';
    if(job.state==='failed')return job.error?errorLine(t(k[0]+'失败',k[1]+' failed'),job.error,API.jobError(job),job.updated_at,repo,superseded):'<span class="'+(superseded?'text-warn':'text-danger')+'">'+t(k[0]+'失败',k[1]+' failed')+'</span>';
    if(job.state==='running')return t('正在'+k[0],k[1]+' running');
    if(job.state==='queued')return t(k[0]+'排队中',k[1]+' queued');
    if(job.state==='canceled'||job.state==='cancelled')return t(k[0]+'已取消 ',k[1]+' canceled ')+at;
    return t('最近'+k[0]+' ','Last '+k[1].toLowerCase()+' ')+at;
  }
  function currentLine(r){
    const jobs=R.currentJobs(r),active=jobs.find(M.active),failure=jobs.find(j=>j.state==='failed');
    if(active)return jobLine(active,r.name);
    if(failure){
      // A task that finished successfully after the failure makes it history.
      const later=jobs.some(j=>j.state==='succeeded'&&Date.parse(j.updated_at)>Date.parse(failure.updated_at));
      return jobLine(failure,r.name,later);
    }
    const c=R.latestCheck(r);
    if(c&&c.error)return errorLine(t('检查更新失败','Update check failed'),c.error,API.jobError({error:c.error}),c.checked_at,r.name);
    if(c)return t('最近检查 ','Last checked ')+esc(A.clock(c.checked_at))+' · '+(c.no_changes?t('无变化','No changes'):t('检查完成','Completed'));
    return jobLine(jobs[0],r.name);
  }
  function diskLabel(bytes) {
    const units=['B','K','M','G','T'];let unit=0;
    while(bytes>=1000&&unit<units.length-1){bytes/=1000;unit++;}
    return (unit?bytes.toFixed(1):String(bytes))+' '+units[unit]+t(' 磁盘占用',' disk usage');
  }
  function card(r) {
    const d=details.get(r.name)||r, st=R.state(d), href='/sourcegraph/repo?repo='+encodeURIComponent(r.name);
    const h=R.head(r), v=R.servable(d), others=Object.keys(r.heads||{}).length-1;
    const version=!h?t('等待首次同步','Awaiting first sync'):v&&v.commit!==h.commit?t('最新 ','head ')+A.short(h.commit)+t(' · 可查 ',' · searchable ')+A.short(v.commit):A.short(h.commit);
    const timing=[r,d,...Object.values(d.scopes||{})].filter(x=>x.last_indexed_at&&x.last_index_duration_seconds>0).sort((a,b)=>Date.parse(b.last_indexed_at)-Date.parse(a.last_indexed_at))[0];
    const duration=timing?t('上次索引耗时 ','Last index ')+Number(timing.last_index_duration_seconds.toFixed(2))+t(' 秒',' s'):'';
    const usage=r.disk_usage;
    const disk=usage&&Number.isFinite(usage.bytes)?diskLabel(usage.bytes):t('磁盘待统计','Disk usage pending');
    const canSearch=v&&st!=='disabled'&&st!=='deleted';
    return '<article class="field relative flex flex-col p-5 transition-colors hover:bg-ink/[0.05]">'+
      '<div class="flex items-start gap-4"><a href="'+href+'" class="min-w-0 break-words font-mono text-[15px] font-medium leading-snug after:absolute after:inset-0 after:content-[\'\']">'+esc(r.name).replace('/','/<wbr>')+'</a>'+A.noPermissionTag(r)+A.appInstallTag(r)+'<span class="ml-auto shrink-0 pt-0.5">'+A.status(st)+'</span></div>'+
      '<div class="mt-4 space-y-1 text-[13px] text-muted"><div class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1" data-card-mode><span>'+M.indexModeLabel(r.index_mode)+(r.index_mode==='monorepo'?' · '+t((r.path_groups||[]).length+' 个分组',(r.path_groups||[]).length+' groups'):'')+'</span><span class="text-[12px]" title="'+esc(timing?t('最近一次完成的索引；Monorepo 为单个分组耗时，仅供参考','Most recently completed index; monorepo timing is for one group, for reference'):'')+'">'+esc(duration)+'</span></div><div class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1" data-card-branch><span class="font-mono text-[12.5px]">'+(h?'<span class="text-ink">'+esc(h.branch)+'</span> ':'')+version+(others>0?'<span class="font-sans"> · '+t('另 '+others+' 个分支','+'+others+' branches')+'</span>':'')+'</span><span class="text-[12px]" title="'+esc(t('Git 与已发布索引合计','Git and published indexes combined')+(usage?' · '+A.clock(usage.sampled_at):''))+'">'+esc(disk)+'</span></div></div>'+
      A.webhookLine(r,'mt-1 text-[12.5px]')+A.tagChips(r.tags,'mt-2')+
      '<div class="mt-auto flex items-center gap-3 pt-5 text-[13px] text-muted"><span class="min-w-0 flex flex-wrap gap-x-1"><span class="min-w-0 max-w-full">'+currentLine(d)+'</span><span data-next-sync="'+esc(r.next_sync_at||'')+'"></span></span>'+
      '<a href="'+(canSearch?'/sourcegraph/?repo='+encodeURIComponent(r.name):href)+'" class="relative z-10 ml-auto shrink-0 rounded-control px-2 py-1 hover:bg-ink/[0.05] hover:text-ink">'+(canSearch?t('搜索','Search'):t('详情','Details'))+'</a></div></article>';
  }
  function updateSyncTimes(){
    document.querySelectorAll('[data-next-sync]').forEach(el=>{
      const at=Date.parse(el.dataset.nextSync);
      if(!Number.isFinite(at)){el.textContent='';return;}
      const seconds=Math.max(0,Math.ceil((at-Date.now())/1000));
      const parts=[Math.floor(seconds/3600),Math.floor(seconds/60)%60,seconds%60];
      if(!parts[0])parts.shift();
      const remaining=parts.map(n=>String(n).padStart(2,'0')).join(':');
      el.textContent=seconds?t('，下次同步 '+remaining+' 后',', next sync in '+remaining):t('，等待调度',', awaiting scheduling');
      el.title=t('到期后由每分钟扫描器入队；已有任务时不重复排队','Queued by the minute scanner when due; active work is not duplicated');
    });
  }
  const syncTicker=setInterval(()=>{if(!document.hidden)updateSyncTimes();},1000);
  window.addEventListener('pagehide',()=>clearInterval(syncTicker),{once:true});
  function render() {
    errorDetails.clear();
    $('#add').innerHTML=(A.user()?'':A.ICON.lock)+'<span>'+t(A.user()?'登记仓库':'登录后登记仓库',A.user()?'Register a repository':'Sign in to register')+'</span>';
    const deleted=rows.some(r=>r.deleted);
    $('#show-deleted-wrap').classList.toggle('hidden',!deleted||!A.canManage());$('#show-deleted-wrap').classList.toggle('flex',deleted&&A.canManage());
    renderControls();renderVisibility();renderTags();
    const f=$('#filter').value.toLowerCase(),list=rows.filter(r=>($('#show-deleted').checked||!r.deleted)&&r.name.toLowerCase().includes(f)&&matchesManager(r)&&matchesVisibility(r)&&matchesTags(r));
    if(sortChoice==='disk')list.sort((a,b)=>diskBytes(b)-diskBytes(a)||a.name.localeCompare(b.name));
    const live=rows.filter(r=>!r.deleted);
    $('#summary').textContent=loaded?t(live.length+' 个仓库',live.length+' repositories'):'';
    const pages=Math.max(1,Math.ceil(list.length/pageSize));if(page>pages)page=pages;
    shown=list.slice((page-1)*pageSize,page*pageSize);
    renderPager(pages,list.length);
    $('#cards').innerHTML=shown.map(card).join('');A.bindAppInstallTags($('#cards'),()=>load());updateSyncTimes();$('#empty').classList.toggle('hidden',!loaded||!!list.length);
    $('#empty').textContent=rows.length?t('没有匹配的仓库','No repository matches'):t('还没有登记仓库','No repositories yet');
    $('#updated').textContent=last?t('更新于 ','updated ')+A.clock(last):'';
  }
  // Pager next to the update time: previous / page of pages / next, and the page size.
  let shown=[];
  function renderPager(pages,total){
    const btn=(id,label,off)=>'<button type="button" id="'+id+'" class="rounded-control px-2 py-1 hover:bg-sand hover:text-ink disabled:pointer-events-none disabled:opacity-35"'+(off?' disabled':'')+' aria-label="'+label+'">'+(id==='page-prev'?'‹':'›')+'</button>';
    $('#pager').innerHTML=!loaded||!total?'':(pages>1?btn('page-prev',t('上一页','Previous page'),page<=1)+'<span class="min-w-[44px] text-center font-mono">'+page+' / '+pages+'</span>'+btn('page-next',t('下一页','Next page'),page>=pages):'')+
      '<label class="ml-1 inline-flex items-center gap-1.5"><span>'+t('每页','Per page')+'</span><select id="page-size" class="rounded-control bg-ink/[0.04] px-2 py-1 text-[12.5px] text-ink outline-none">'+PAGE_SIZES.map(n=>'<option value="'+n+'"'+(n===pageSize?' selected':'')+'>'+n+'</option>').join('')+'</select></label>';
    const go=d=>{page+=d;syncURL();window.scrollTo({top:$('#filter').getBoundingClientRect().top+scrollY-80,behavior:'smooth'});};
    if($('#page-prev'))$('#page-prev').onclick=()=>go(-1);
    if($('#page-next'))$('#page-next').onclick=()=>go(1);
    if($('#page-size'))$('#page-size').onchange=e=>{pageSize=+e.target.value;page=1;syncURL();};
  }
  // Card details (versions, last job) come from availability, a few repositories at a time; the shown page first.
  async function loadDetails(){
    const stale=r=>!r.deleted&&(details.get(r.name)?.observed_at!==r.observed_at||details.get(r.name)?.disk_usage?.sampled_at!==r.disk_usage?.sampled_at);
    const queue=[...shown.filter(stale),...rows.filter(r=>stale(r)&&!shown.includes(r))].slice(0,60);
    if(!queue.length)return;
    await Promise.all(Array.from({length:3},async()=>{for(let r=queue.shift();r;r=queue.shift()){try{details.set(r.name,await API.repo(r.name));}catch{}}}));
    render();
  }
  async function load() {
    try {rows=await API.catalog();loaded=true;last=new Date().toISOString();$('#load-error').textContent='';render();loadDetails();}
    catch(e){$('#load-error').textContent=M.error(e);if(!loaded)$('#summary').textContent='';throw e;}
  }
  // Only sources with a configured host can register repositories; the editable source is preselected.
  // The update mode follows the chosen code source (all use scheduled checks).
  let sourceList=[];
  function renderUpdateMode(){renderSyncInterval();}
  async function loadSources(){const select=$('#f-code-provider');try{const list=(await API.request('/v1/code-sources')).filter(s=>s.host);sourceList=list;const chosen=select.value||(list.find(s=>s.editable)||list[0])?.id||'';select.innerHTML=list.map(s=>'<option value="'+esc(s.id)+'" title="'+esc(s.host)+'">'+esc(s.name)+'</option>').join('');select.value=list.some(s=>s.id===chosen)?chosen:(list[0]?.id||'');renderUpdateMode();}catch(e){$('#form-error').textContent=M.error(e);}}
  // Administrators always register; others only when the site allows user repositories.
  function canRegister(){return A.canManage()||!!(A.user()&&API.policy&&API.policy.user_repositories);}
  function open(){if(!M.manage(canRegister()))return;loadSources();$('#drawer').classList.remove('hidden');$('#drawer aside').setAttribute('role','dialog');$('#drawer aside').setAttribute('aria-modal','true');setTimeout(()=>$('#f-name').focus(),30);}
  function close(){if(submitting)return;$('#drawer').classList.add('hidden');const q=new URLSearchParams(location.search);q.delete('new');history.replaceState(null,'',location.pathname+(q.size?'?'+q:''));$('#add').focus();}
  $('#add').onclick=()=>{const q=new URLSearchParams(location.search);q.set('new','1');history.replaceState(null,'',location.pathname+'?'+q);open();};
  document.querySelectorAll('[data-close]').forEach(b=>b.onclick=e=>{e.preventDefault();close();});
  document.addEventListener('keydown',e=>{if(e.key==='Escape')close();if(e.key==='Tab'&&!$('#drawer').classList.contains('hidden')){const ns=[...$('#drawer').querySelectorAll('button,input,select')].filter(n=>!n.disabled);const a=ns[0],z=ns[ns.length-1];if(e.shiftKey&&document.activeElement===a){e.preventDefault();z.focus();}else if(!e.shiftKey&&document.activeElement===z){e.preventDefault();a.focus();}}});
  $('#f-name').addEventListener('input',()=>{$('#form-error').textContent='';});
  // Visibility: public unless the registrant chooses otherwise.
  const VISIBILITY_HELP={public:['所有人可搜索和查看，包括未登录访客。','Anyone can search and view it, including visitors who are not signed in.'],private:['未登录访客看不到；登录用户或持有有效 Token 的调用方可以搜索和查看。','Hidden from visitors who are not signed in; signed-in users and callers with a valid token can search and view it.']};
  function renderVisibilityHelp(){const h=VISIBILITY_HELP[$('#f-visibility').value]||VISIBILITY_HELP.public;$('#f-visibility-help').textContent=t(h[0],h[1])+t('仓库管理员之后可在「设置」中调整。',' Repository managers can change it later in Settings.');}
  $('#f-visibility').addEventListener('change',renderVisibilityHelp);renderVisibilityHelp();
  $('#f-sync-interval').addEventListener('change',()=>{$('#form-error').textContent='';});
  $('#f-code-provider').addEventListener('change',()=>{renderUpdateMode();});
  // A name registered by someone else may be hidden; point to its registrant instead.
  function taken(c){const who=c&&c.name?c.name+(c.email?' ('+c.email+')':''):'';return who?t('该仓库已由 '+who+' 登记。如需管理，请联系对方将你加入仓库管理员','This repository is already registered by '+who+'. To manage it, ask them to add you as a repository manager'):t('该仓库已登记。如需管理，请联系站点管理员将你加入仓库管理员','This repository is already registered. To manage it, ask a site administrator to add you as a repository manager');}
  // Registration checks that the repository can be fetched with the caller's tokens before
  // storing anything; the form stays locked meanwhile and keeps its content when it fails.
  const ACCESS={
    GIT_CREDENTIAL_UNAVAILABLE:['这个代码源还没有可用的授权，无法拉取该仓库。请在用户设置里添加访问令牌。','This code source has no usable authorization, so the repository cannot be fetched. Add an access token in user settings.'],
    GIT_AUTH_FAILED:['代码服务拒绝了当前授权，可能已过期或被撤销。请在用户设置里更新访问令牌。','The code host rejected the authorization; it may have expired or been revoked. Update the access token in user settings.'],
    GIT_ACCESS_DENIED:['当前可用的授权没有读取该仓库的权限。请在用户设置里换成能读取它的访问令牌。','The available authorization cannot read this repository. Use an access token that can read it.'],
    GIT_REPOSITORY_UNAVAILABLE:['找不到该仓库，或当前授权看不到它。请先核对仓库名；仓库存在时，确认你有读权限（GitHub 等代码源请换成能读取它的访问令牌）。','Repository not found, or the authorization cannot see it. Check the name first; if it exists, make sure you can read it (for GitHub and other code sources, use an access token that can read it).'],
    GIT_FETCH_FAILED:['暂时连不上代码服务，请稍后重新检查。','The code host cannot be reached right now; check again shortly.'],
    ACCESS_CHECK_TIMEOUT:['代码服务没有及时响应，请稍后重新检查。','The code host did not answer in time; check again shortly.']};
  let accessCode='';
  function formStatus(text){$('#form-status').textContent=text;}
  // While locked the form is inert and the button shows a spinner and the current step.
  function lock(on,label){submitting=on;$('#form').inert=on;$('#form').setAttribute('aria-busy',String(on));document.querySelectorAll('#drawer [data-close]').forEach(b=>b.disabled=on);$('#submit').disabled=on;if(on)$('#submit').innerHTML=A.spinner()+esc(label);else $('#submit').textContent=t('登记并准备','Register and prepare');}
  function showAccess(code){
    accessCode=code;$('#access-help').classList.toggle('hidden',!code);if(!code)return;
    const token=!['GIT_FETCH_FAILED','ACCESS_CHECK_TIMEOUT'].includes(code);
    $('#access-help-text').textContent=t(ACCESS[code][0],ACCESS[code][1])+(token?t('表单内容已保留，绑定后回到这里点「重新检查」。',' The form is kept; come back and choose Check again after binding.'):'');
    $('#access-settings').classList.toggle('hidden',!token);
  }
  $('#access-settings').onclick=()=>{window.open('/sourcegraph/user-settings#code-source-tokens','_blank','noopener');$('#access-retry').focus();};
  $('#access-retry').onclick=()=>submit();
  async function submit(e){if(e)e.preventDefault();if(submitting||!M.manage(canRegister())||!$('#form').reportValidity())return;let body,handoff=false;
    try {const name=M.repositoryName($('#f-name').value);if(rows.some(r=>r.name===name))throw new Error(t('该仓库已登记，请到详情页修改','This repository is already registered. Edit it from its details page'));body={name,git_timeout_minutes:M.gitTimeout($('#f-git-timeout').value),code_provider:$('#f-code-provider').value,index_mode:$('#f-index-mode').value,policy:{branches:branchInput.value(),...(branchInput.usesDefault()?{default_branch:true}:{})},...(()=>{const v=$('#f-sync-interval').value;return v==='manual'?{manual_updates:true,sync_interval_minutes:M.DEFAULT_SYNC_INTERVAL_MINUTES}:{sync_interval_minutes:v==='push'?M.DEFAULT_SYNC_INTERVAL_MINUTES:M.syncInterval(v)};})(),tags:tagInput.value()};body.public_read=$('#f-visibility').value==='public';if(body.index_mode==='monorepo')body.path_groups=pathInput.value();}
    catch(e){$('#form-error').textContent=e.message;return;}
    $('#form-error').textContent='';showAccess('');lock(true,t('检查中','Checking'));formStatus(t('正在检查能否拉取该仓库，通过后登记…','Checking that the repository can be fetched, then registering…'));
    try {const r=await API.request('/api/admin/v1/repos',{method:'POST',body,headers:{'Idempotency-Key':keys.get(body)}});keys.done(body);const raised=(r.warnings||[]).some(w=>w.code==='SYNC_INTERVAL_RAISED');A.toast(raised?t('已登记，首轮同步已排队；同步间隔按 30 分钟设置','Registered, first sync queued; the sync interval is 30 minutes'):t('已登记，首轮同步已排队','Registered, first sync queued'),raised?'bad':undefined);location.assign('/sourcegraph/repo?repo='+encodeURIComponent(r.name)+'&tab=jobs');}
    catch(e){formStatus('');if(ACCESS[e.code])showAccess(e.code);else $('#form-error').textContent=e.code==='REPOSITORY_EXISTS'?taken(e.creator):M.error(e);}
    finally{if(!handoff)lock(false);}
  }
  $('#submit').onclick=submit;$('#form').onsubmit=submit;
  // Any filter change starts again at the first page.
  function filter(){page=1;syncURL();}
  function syncURL(){sortChoice=$('#sort').value;const p=new URLSearchParams();if(scopeChoice.join(',')!=='mine')p.set('scope',scopeChoice.join(','));if(tagChoice.length)p.set('tags',tagChoice.join(','));if($('#filter').value)p.set('q',$('#filter').value);if(managerChoice)p.set('manager',managerChoice);if(sortChoice)p.set('sort',sortChoice);if($('#show-deleted').checked)p.set('deleted','1');if(pageSize!==PAGE_SIZES[0])p.set('size',pageSize);if(page>1)p.set('page',page);const keep=new URLSearchParams();FILTER_PARAMS.forEach(k=>{if(p.has(k))keep.set(k,p.get(k));});try{localStorage.setItem(FILTER_KEY,keep.toString());}catch(_){}history.replaceState(null,'',location.pathname+(p.size?'?'+p:'')+location.hash);render();}
  document.addEventListener('click',e=>{for(const d of [$('#scope-filter'),$('#tag-filter')])if(d.open&&!d.contains(e.target))d.open=false;});document.addEventListener('keydown',e=>{if(e.key==='Escape'){$('#scope-filter').open=false;$('#tag-filter').open=false;}});
  $('#filter').oninput=filter;$('#show-deleted').onchange=filter;$('#sort').onchange=filter;
  $('#manager-filter').onfocus=()=>{$('#manager-filter').select();managerOptions(true);};
  $('#manager-filter').oninput=()=>{if(!$('#manager-filter').value.trim()&&managerChoice){managerChoice='';filter();}managerOptions(true);};
  $('#manager-filter').onblur=()=>{managerOptions(false);renderControls();};
  $('#manager-filter').onkeydown=e=>{if(e.key==='Escape')$('#manager-filter').blur();if(e.key==='Enter'){const first=$('#manager-options [data-manager]:not([data-manager=""])');if(first)first.dispatchEvent(new MouseEvent('mousedown'));}};
  document.addEventListener('langchange',()=>{render();renderVisibilityHelp();if(accessCode)showAccess(accessCode);if(!submitting)$('#submit').textContent=t('登记并准备','Register and prepare');renderSyncInterval();branchInput.refresh();pathInput.refresh();tagInput.refresh();});
  document.addEventListener('app:auth',()=>{render();renderSyncInterval();});
  const poller=M.poll(load,10000,60);
  App.ready.then(()=>{render();poller.refresh();if(initial.get('new')==='1'||location.hash==='#new')open();});
})();
