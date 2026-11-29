(function () {
  'use strict';
  const A=App,M=Management,R=A.Repo,t=A.t,esc=A.esc,$=s=>document.querySelector(s),p=new URLSearchParams(location.search);
  let routeName='';try{if(location.pathname.startsWith('/sourcegraph/repos/'))routeName=decodeURIComponent(location.pathname.slice('/sourcegraph/repos/'.length));}catch(_){}
  const name=p.get('repo')||routeName,enc=encodeURIComponent(name||''),endpoint='/api/admin/v1/repo?repo='+enc;
  if(name&&!p.has('repo'))p.set('repo',name);
  const TABS=[['overview','概览','Overview'],['versions','版本','Versions'],['jobs','任务','Jobs'],['plugins','插件','Plugins'],['errors','查询错误','Query errors'],['policy','设置','Settings']];
  // The query errors tab is for the repository's managers and site administrators.
  const shownTabs=()=>TABS.filter(x=>x[0]!=='errors'||canRepo());
  const JOB_PAGE=20;
  let tab=TABS.some(x=>x[0]===p.get('tab'))?p.get('tab'):'overview',repo=null,draft=null,preview=null,busy=false,loading=false,versionLimit=20,jobLimit=JOB_PAGE;
  let branchInput=null,pathInput=null,tagInput=null;
  // Tag suggestions come from the repositories the signed-in user manages.
  async function managedTags(){const me=A.user();if(!me)return [];const rows=await API.catalog();return rows.filter(r=>(Array.isArray(r.managers)&&r.managers.some(p=>p&&p.id===me.id))||r.created_by===me.id).flatMap(r=>r.tags||[]);}
  const keys=M.operationKeys();
  const maintenance=RepoMaintenance.mount({repository:()=>repo,canManage:()=>canRepo(),busy:value=>{busy=value;},isBusy:()=>busy,reload:()=>load(true),jobs:()=>{tab='jobs';p.set('tab',tab);history.replaceState(null,'',location.pathname+'?'+p);}});
  const btn2='rounded-control bg-ink/[0.05] px-3 py-1.5 text-[13.5px] hover:bg-ink/[0.08]';
  const act='shrink-0 inline-flex items-center gap-1 rounded-control px-2 py-1 text-[13px] text-muted hover:bg-ink/[0.05] hover:text-ink disabled:opacity-40';
  const SEP=' <span class="px-1 text-muted/50">·</span> ';
  const KIND={prepare:['更新索引','Prepare'],sync:['同步','Sync'],index:['建索引','Index']};
  const mono=s=>'<span class="font-mono text-[13.5px]">'+s+'</span>';
  const codeHref=sha=>'/sourcegraph/code?repo='+enc+'&commit='+encodeURIComponent(sha);

  function setTab(k){tab=k;p.set('tab',k);history.replaceState(null,'',location.pathname+'?'+p);render();}
  function keep(v){return v.days?[v.days,t('天','days')]:[v.count,t('个提交','commits')];}
  function canRepo(){return !!(repo&&repo.can_manage)||A.canManage();}
  function canPrepare(){return !!(API.policy.public_prepare||canRepo());}
  function prepareLabel(label){if(canPrepare())return label;const why=A.user()?t('需管理权限','management permission required'):t('需登录','sign-in required');return A.ICON.lock+'<span>'+label+'</span><span class="sr-only"> · '+why+'</span>';}
  function prepareTitle(){return canPrepare()?'':A.user()?t('需管理权限','Management permission required'):t('登录后可用','Available after sign-in');}
  function ago(x){
    if(!A.validTime(x))return '-';
    const m=Math.max(0,Math.round((Date.now()-Date.parse(x))/60000));
    if(m<60)return t(m+' 分钟前',m+'m ago');const h=Math.round(m/60);if(h<48)return t(h+' 小时前',h+'h ago');const d=Math.round(h/24);return t(d+' 天前',d+'d ago');
  }
  function span(ms){if(!Number.isFinite(ms)||ms<0)return '';const s=Math.round(ms/1000);if(s<60)return s+'s';const m=Math.round(s/60);if(m<60)return m+'m';return Math.floor(m/60)+'h'+(m%60?m%60+'m':'');}
  function kindName(k){const x=KIND[k]||[k,k];return t(x[0],x[1]);}
  // The prepare action that redoes a job: a prepare job is an index of its
  // commit (a sync while its commit was not resolved yet), a content-only
  // one downloads contents again.
  function retryKind(j){return j.kind!=='prepare'?j.kind:j.content_only?'content':j.commit?'index':'sync';}
  // A content-only prepare downloads contents without building an index.
  function jobName(j){return j.content_only?t('下载内容','Download contents'):kindName(j.kind);}
  // Who asked: a person (managers see requested_by and requesters), or the service credential.
  function requester(actor){if(!actor)return '';const parts=actor.split(':'),id=parts[0]==='sso'?parts[1]:parts[0]==='api-key'?parts[1]:'',p=id&&repo.requesters?.[id];const who=p?(p.name||p.email||id):id||t('服务凭证','service credential');return who+(parts[0]==='api-key'?t(' · Token',' · token'):'');}
  function jobOrigin(j){return (j.origin==='reader'?t('普通读者','Reader'):t('手动','Manual'))+(j.requested_by?' · '+requester(j.requested_by):'');}
  function readerAudit(){const rows=(repo.prepare_audit||[]).slice().reverse();if(!rows.length)return '';const result={accepted:t('已受理','accepted'),joined:t('已合并','joined'),ready:t('已就绪','ready'),limited:t('被限流','limited'),rejected:t('被拒绝','rejected')};
    return '<details class="mb-8 rounded-doc bg-sand p-4"><summary class="cursor-pointer text-[14px]">'+t('准备请求审计（'+rows.length+' 条）','Preparation requests ('+rows.length+')')+'</summary><p class="mt-3 text-[13px] text-muted">'+t('仅仓库管理员和站点管理员可见；保留最近 256 条。','Visible to repository managers and site administrators; the latest 256 are kept.')+'</p><div class="mt-4 max-h-80 overflow-auto space-y-3">'+rows.map(a=>'<div class="text-[13px] break-all"><div>'+esc(M.time(a.at))+' · '+esc(a.mode==='content'?t('内容','content'):t('完整','full'))+' · '+esc(a.origin==='reader'?t('普通读者','reader'):t('管理员','manager'))+' · '+esc(requester(a.actor))+'</div><div class="font-mono">'+esc(result[a.result]||a.result)+(a.code?' · '+esc(a.code):'')+' · '+esc(a.group||'')+(a.group?' · ':'')+esc(a.commit?A.short(a.commit):'—')+'</div></div>').join('')+'</div></details>';}
  function readerStorage(){const r=repo.reader_snapshots;if(!r||(!r.versions&&!r.enabled))return [];const e=r.last_eviction,why={quota:t('份额','share'),storage:t('存储','storage'),expired:t('到期','expired')};
    return [[t('读者快照','Reader snapshots'),esc(String(r.versions))+sub(esc(t('每组份额 '+r.quota_per_group+' · 保留 '+r.retention_days+' 天','share '+r.quota_per_group+' per group · kept '+r.retention_days+' days')+(e?t(' · 最近淘汰 '+e.versions+' 个（'+(why[e.reason]||e.reason)+'）'+A.clock(e.at),' · last released '+e.versions+' ('+(why[e.reason]||e.reason)+') '+A.clock(e.at)):''))),'']];}
  function jobRecoveredAt(j){return R.recoveredAt(repo,j);}
  function jobText(j){
    if(!j)return '<span class="text-muted">'+t('暂无保留任务','No retained jobs')+'</span>';
    const k=KIND[j.kind]||[j.kind,j.kind], at=mono(esc(A.clock(j.updated_at||j.created_at)));
    if(jobRecoveredAt(j))return '<span class="text-muted">'+t('后续检查或任务已恢复 · ','Recovered by a later check or task · ')+esc(A.clock(jobRecoveredAt(j)))+'</span>';
    if(j.state==='failed')return '<span class="'+API.tone(j.error)+'">'+t(k[0]+'失败',k[1]+' failed')+(j.error?' · '+esc(API.jobError(j)):'')+'</span>';
    if(j.state==='running')return t('正在'+k[0],k[1]+' running');
    if(j.state==='queued')return t(k[0]+'排队中',k[1]+' queued');
    if(j.state==='canceled'||j.state==='cancelled')return t('已取消','Canceled')+' · '+at;
    return t(k[0]+'完成',k[1]+' done')+' · '+at;
  }
  function deckTail(st){
    const v=R.servable(repo);
    if(st==='ready')return mono(A.short(v&&v.commit))+SEP+t(A.clock(repo.observed_at)+' 更新','updated '+A.clock(repo.observed_at));
    if(st==='stale')return t('搜索使用 ','Search uses ')+mono(A.short(v&&v.commit));
    if(st==='preparing')return t('完成后即可搜索','Search opens when it finishes');
    if(st==='failed')return t('准备失败，暂时不能搜索','Preparation failed; not searchable yet');
    if(st==='pending')return t('检查更新后开始准备','Check for updates to start preparing');
    if(st==='missing')return t('本地数据缺失，检查更新后恢复','Local data is missing; check for updates to restore it');
    if(st==='deleted')return t('不再提供查询','No longer serving searches');
    return t('不接受新的搜索','Not accepting searches');
  }
  function header(){
    const u=A.user();
    const st=R.state(repo), h=R.head(repo), branches=repo.policy.branches||[];
    $('#title').innerHTML=A.esc(repo.name)+A.noPermissionTag(repo)+A.tagChips(repo.tags,'mt-2 font-sans');
    $('#deck').innerHTML=A.status(st).replace('inline-flex items-center gap-1.5 whitespace-nowrap text-[13px]','whitespace-nowrap text-ink').replace('class="dot ','class="dot mr-1.5 align-middle ')+
      (branches.length?SEP+mono(esc(branches.length>1?branches[0]+' +'+(branches.length-1):branches[0]||(h&&h.branch)||'')):'')+SEP+deckTail(st);
    // Why updates are paused, or manual only (managers may resume).
    $('#webhook-state').innerHTML=A.webhookLine(repo,'mt-1.5 text-[13px]')+(repo.updates_paused&&u&&canRepo()?'<button id="resume-updates" class="mt-1.5 text-[13px] underline underline-offset-2 hover:text-ink disabled:opacity-40" '+(busy?'disabled':'')+'>'+t('恢复更新','Resume updates')+'</button>':'');
    const resume=$('#resume-updates');
    if(resume)resume.onclick=async()=>{if(!window.confirm(t('恢复更新？之后将继续按计划检查更新；如果代码平台上的仓库已不存在，同步会失败。','Resume updates? Scheduled checks start again; if the repository no longer exists on its code host, syncing fails.')))return;resume.disabled=true;try{await API.request('/api/admin/v1/repo/resume-updates?repo='+enc,{method:'POST',body:{}});A.toast(t('已恢复更新','Updates resumed'));await load(true);}catch(e){resume.disabled=false;A.toast(M.error(e));}};
    $('#search').href='/sourcegraph/?repo='+enc;$('#search').classList.toggle('hidden',!R.servable(repo)||!repo.enabled||repo.deleted);
    $('#sync').disabled=busy||!repo.enabled||repo.deleted||(!!u&&!canRepo());$('#sync').className='inline-flex items-center gap-1.5 '+btn2+' disabled:opacity-40';$('#sync').innerHTML=prepareLabel(t('检查更新','Check for updates'));$('#sync').title=prepareTitle();
    $('#manage').innerHTML=(u&&canRepo()?'':A.ICON.lock)+t('管理','Manage')+A.ICON.chevron;
    const items=repo.deleted?[['purge','重试永久删除','Retry permanent deletion']]:[['policy','修改设置','Edit settings'],['index','新增索引','Add index'],['cleanup','清理落后索引','Clean old indexes'],['toggle',repo.enabled?'停用仓库':'启用仓库',repo.enabled?'Disable':'Enable'],['delete','删除仓库','Delete']];
    if(u&&!canRepo()){$('#manage-menu').innerHTML='<div class="flex items-center gap-1.5 px-2 py-1.5 text-[12.5px] text-muted">'+A.ICON.lock+t('无权限：只有仓库管理员和站点管理员可以操作','No permission: only repository managers and site administrators can act')+'</div>';}else
    $('#manage-menu').innerHTML=(u?'':'<div class="px-2 pb-1.5 pt-1 text-[12.5px] text-muted">'+t('登录后可用','Available after sign-in')+'</div>')+items.map(x=>'<button data-act="'+x[0]+'" class="block w-full rounded-control px-2 py-1.5 text-left hover:bg-sand '+(['delete','purge'].includes(x[0])?'text-danger':'')+'">'+t(x[1],x[2])+'</button>').join('');
    $('#manage-menu').querySelectorAll('[data-act]').forEach(b=>b.onclick=()=>{b.closest('details').open=false;if(!M.manage(canRepo()))return;if(b.dataset.act==='policy')setTab('policy');else if(['index','cleanup','delete','purge'].includes(b.dataset.act))maintenance.open(b.dataset.act);else confirm(b.dataset.act);});
    if(tab==='errors'&&!canRepo())tab='overview';
    $('#tabs').innerHTML=shownTabs().map(x=>'<button data-tab="'+x[0]+'" class="pb-1 '+(tab===x[0]?'text-ink shadow-[inset_0_-1.5px_0_currentColor]':'text-muted hover:text-ink')+'">'+t(x[1],x[2])+'</button>').join('');
    $('#tabs').querySelectorAll('[data-tab]').forEach(b=>b.onclick=()=>setTab(b.dataset.tab));
  }

  function heading(title,sum){return '<div class="flex flex-wrap items-baseline gap-x-4 gap-y-1"><h2 class="text-[16px] font-medium">'+title+'</h2>'+(sum?'<span class="text-[14px] text-muted">'+sum+'</span>':'')+'</div>';}
  // One card, one hairline per row; the aside wraps under the value on narrow screens.
  function rows(list){return '<dl class="field px-5 py-1 text-[14px]">'+list.map((r,i)=>'<div class="flex flex-wrap items-center gap-x-6 gap-y-1 py-3.5'+(i?' border-t rule':'')+'"><dt class="w-20 shrink-0 break-all text-muted">'+r[0]+'</dt><dd class="min-w-0 flex-1">'+r[1]+'</dd>'+(r[2]?'<dd class="flex items-center">'+r[2]+'</dd>':'')+'</div>').join('')+'</dl>';}
  function figure(value,unit,label){return '<div><div class="font-display text-[32px] font-medium leading-none tracking-tight">'+value+(unit?'<span class="ml-1 text-[16px] text-muted">'+unit+'</span>':'')+'</div><div class="type-fig mt-2">'+label+'</div></div>';}
  const sub=s=>'<span class="block text-[13px] text-muted sm:ml-3 sm:inline">'+s+'</span>';
  function activeFor(commit,kind){return R.jobs(repo).find(j=>M.active(j)&&(!kind||j.kind===kind)&&(!commit||j.commit===commit));}
  function prepareButton(commit,label,group=''){return '<button data-group="'+esc(group)+'" data-prepare="'+esc(commit)+'" class="'+act+'" title="'+esc(prepareTitle())+'" '+(busy?'disabled':'')+'>'+prepareLabel(label)+'</button>';}

  function scopeCards(){
    if(repo.index_mode!=='monorepo')return '';
    return '<div class="mt-12">'+heading(t('监听范围','Watched scopes'),M.indexModeLabel(repo.index_mode))+'<div class="mt-4 grid gap-3 md:grid-cols-2">'+(repo.path_groups||[]).map(group=>{
      const scope=repo.scopes?.[group.name]||{}, jobs=R.jobs(repo).filter(j=>j.group===group.name), ready=R.versions(scope), current=jobs.find(M.active);
      const timing=M.indexTiming(scope);
      return '<article class="field min-w-0 p-4"><div class="flex items-center gap-3"><h3 class="min-w-0 flex-1 break-all font-mono text-[14px]">'+esc(group.name)+'</h3>'+'<button data-group-sync="'+esc(group.name)+'" class="'+act+'" '+(busy||repo.deleted||!repo.enabled?'disabled':'')+'>'+prepareLabel(t('检查更新','Check updates'))+'</button></div>'+
        '<ul class="mt-2 space-y-1 font-mono text-[12.5px] text-muted">'+group.paths.map(path=>'<li class="break-all">'+esc(path)+'</li>').join('')+'</ul>'+
        '<p class="mt-3 text-[13px]">'+(current?jobText(current):t(ready.length+' 个已索引版本',ready.length+' indexed versions'))+'</p>'+
        (A.validTime(scope.last_indexed_at)?'<p class="mt-1 text-[12.5px] text-muted">'+t('最近索引完成：','Last indexed: ')+esc(M.time(scope.last_indexed_at))+'</p>':'')+
        (timing?'<p class="mt-1 text-[12.5px] text-muted">'+esc(timing)+'</p>':'')+'</article>';
    }).join('')+'</div></div>';
  }
  function overview(){
    const vs=R.versions(repo), v=R.servable(repo), k=keep(repo.policy), jobs=R.jobs(repo), live=repo.enabled&&!repo.deleted;
    const heads=[...new Set([...(repo.policy.branches||[]),...(repo.policy.default_branch&&repo.default_branch?[repo.default_branch]:[])])].map(b=>[b,(repo.heads||{})[b]]);
    const headRows=(heads.length?heads:[['','']]).map(([b,c])=>{
      const ok=c&&vs.some(x=>x.commit===c);
      const aside=!c||!live?'':ok?'<span class="text-[13px] text-muted">'+t('已可查询','Searchable')+'</span>':activeFor(c)||activeFor('', 'sync')?'<span class="text-[13px] text-muted">'+t('正在准备','Preparing')+'</span>':prepareButton(c,jobs.some(j=>j.commit===c&&j.state==='failed')?t('重新准备','Prepare again'):t('准备','Prepare'));
      return [heads.length>1?mono(esc(b)):t('最新提交','Latest'),c?mono(A.short(c))+sub(t(A.clock(repo.observed_at)+' 发现','seen '+A.clock(repo.observed_at))):'<span class="text-muted">'+t('等待首次同步','Awaiting first sync')+'</span>',aside];
    });
    return (repo.deleted?'<p class="mb-10 flex items-center gap-2 text-[14px]"><span class="dot text-muted/60"></span>'+t('已标记删除，不再提供查询。在「管理」里重试永久删除，完成剩余数据清理','Marked for deletion and no longer serving. Retry permanent deletion from Manage to finish clearing the remaining data')+'</p>':'')+
      '<div class="grid grid-cols-2 gap-8 lg:grid-cols-4">'+
        figure(String(vs.length),'',t('可查版本','versions'))+
        figure(v&&Number.isFinite(v.files)?v.files.toLocaleString():'-','',t('文件','files'))+
        figure(String((repo.policy.branches||[]).length+Number(!!repo.policy.default_branch)),'',t('监听分支','branches'))+
        figure(k[0],k[1],t('保留','retention'))+
      '</div>'+scopeCards()+
      '<div class="mt-14">'+heading(t('当前版本','Current version'))+'<div class="mt-4">'+rows(headRows.concat([
        [t('可查询','Searchable'),v?mono(A.short(v.commit))+sub(t('提交于 '+A.clock(v.committer_time),'committed '+A.clock(v.committer_time))):'<span class="text-muted">'+t('准备完成后可查询','Available once prepared')+'</span>',v?'<a class="'+act+'" href="'+codeHref(v.commit)+'">'+t('阅读代码','Browse code')+'</a>':''],
        ...(repo.index_mode!=='monorepo'&&M.indexTiming(repo)?[[t('最近索引','Last indexing'),esc(M.indexTiming(repo))+sub(A.validTime(repo.last_indexed_at)?esc(M.time(repo.last_indexed_at)):'')]]:[]),
        [t('最近任务','Last job'),'<span class="text-[13.5px]">'+jobText(jobs[0])+'</span>',jobs.length?'<button data-goto="jobs" class="'+act+'">'+t('查看','View')+'</button>':''],
        ...readerStorage()
      ]))+'</div></div>'+syncInfo()+info();
  }

  // How the repository stays up to date (signed-in callers get repo.sync):
  // update mode, scheduled checks, and the credentials
  // tried in order. Not shown on the repository list.
  function syncInfo(){
    const y=repo.sync;if(!y)return '';
    const blk=x=>'<span class="mt-0.5 block text-[13px] text-muted">'+x+'</span>';
    const when=x=>A.validTime(x)?A.clock(x):'';
    const every=M.syncIntervalLabel(y.interval_minutes);
    const mode=y.mode==='manual'?[t('不自动更新（仅手动）','Not updated automatically (manual only)'),t('定时检查不触发，需要时点「检查更新」','Scheduled checks do not run; use Check for updates when needed')]
      :y.mode==='paused'?[t('已暂停更新','Updates paused'),repo.updates_paused?A.updatesPausedText(repo.updates_paused):(repo.deleted?t('仓库已删除','Repository deleted'):t('仓库已停用','Repository disabled'))]
      :[t('定时检查：'+every,'Checked on a schedule: '+every),''];
    const checks=(y.last_check_at?t('上次 '+when(y.last_check_at),'last '+when(y.last_check_at)):t('尚未检查','not checked yet'))+(y.next_check_at&&y.mode!=='paused'?t('，下次 '+when(y.next_check_at),', next '+when(y.next_check_at)):'');
    const creator=repo.creator?(repo.creator.name||repo.creator.id):t('登记人','the registrant');
    const label=c=>{const who=c.owner==='registrant'?t('登记人 '+creator+' 的','registrant '+creator+"'s"):c.owner==='site'?t('站点的','the site\'s'):t('其他用户的','another user\'s');
      return c.source==='pat'?(c.owner==='site'?t('站点全局访问令牌（PAT）','site-wide access token (PAT)'):who+t('个人访问令牌（PAT）',' personal access token (PAT)')):t('匿名访问（仅公开仓库）','anonymous access (public repositories only)');};
    const creds=y.credential_error?'<span class="text-warn">'+esc(t('没有可用的拉取凭证（'+y.credential_error+'）','No usable credential ('+y.credential_error+')'))+'</span>'
      :'<ol class="space-y-0.5">'+y.credentials.map((c,i)=>'<li>'+(i+1)+'. '+esc(label(c))+(i===0?'<span class="ml-2 text-[12px] text-muted">'+t('优先使用','used first')+'</span>':'')+'</li>').join('')+'</ol>'+blk(t('前一个不可用时依次尝试下一个','The next one is tried when the previous one fails'));
    return '<div class="mt-14">'+heading(t('同步方式','How it stays up to date'))+'<div class="mt-4">'+rows([
      [t('更新方式','Updates'),esc(mode[0])+(mode[1]?blk(esc(mode[1])):''),''],
      [t('定时检查','Scheduled checks'),esc(t('每 ','Every ')+every)+blk(esc(checks)),''],
      [t('拉取凭证','Fetch credentials'),creds,'']
    ])+'</div></div>';
  }

  // Who created and manages the repository. The server returns people to signed-in users only.
  function person(x){return x?esc(x.name||x.id)+(x.email?'<span class="ml-2 text-[13px] text-muted">'+esc(x.email)+'</span>':''):'<span class="text-muted">'+t('未记录','Not recorded')+'</span>';}
  function info(){
    if(!A.user())return '';
    const can=canRepo()&&!repo.deleted, me=A.user().id;
    const list=(repo.managers||[]).map(x=>'<li class="flex flex-wrap items-center gap-x-3 py-1"><span>'+person(x)+'</span>'+(can?'<button data-remove-manager="'+esc(x.id)+'" class="'+act+'">'+(x.id===me?t('退出管理','Leave'):t('移除','Remove'))+'</button>':'')+'</li>').join('')||'<li class="py-1 text-muted">'+t('无，仅站点管理员可管理','None; only site administrators can manage it')+'</li>';
    const add=can?'<form id="add-manager" class="mt-3 flex flex-wrap items-center gap-2"><input id="manager-q" list="manager-options" autocomplete="off" maxlength="128" placeholder="'+esc(t('输入姓名或邮箱搜索用户','Search users by name or email'))+'" class="w-64 max-w-full rounded-control bg-ink/[0.04] px-3 py-1.5 text-[13.5px] outline-none ring-1 ring-transparent focus:ring-ink/20"><datalist id="manager-options"></datalist><button class="'+btn2+'">'+t('添加管理员','Add manager')+'</button><span id="manager-error" class="text-[13px] text-danger"></span></form>':'';
    const note='<p class="mt-3 text-[12.5px] text-muted">'+t('仓库管理员和站点管理员可以修改设置、准备和清理索引、删除仓库，以及增减管理员','Repository managers and site administrators can edit settings, prepare and clean indexes, delete the repository, and add or remove managers')+'</p>';
    return '<div class="mt-14">'+heading(t('仓库信息','Repository info'))+'<div class="mt-4">'+rows([[t('创建者','Creator'),person(repo.creator)],[t('管理员','Managers'),'<ul>'+list+'</ul>'+add+note]])+'</div></div>';
  }
  let managerOptions=new Map(),managerTimer=0;
  function bindManagers(){
    document.querySelectorAll('[data-remove-manager]').forEach(b=>b.onclick=()=>changeManager({remove:b.dataset.removeManager}));
    const q=$('#manager-q');if(!q)return;
    q.oninput=()=>{clearTimeout(managerTimer);const v=q.value.trim();$('#manager-error').textContent='';if(!v||managerOptions.has(v))return;
      managerTimer=setTimeout(async()=>{try{const r=await API.request('/sourcegraph/auth/users/search?q='+encodeURIComponent(v));managerOptions=new Map(r.items.map(u=>[u.email||u.name,u]));$('#manager-options').innerHTML=r.items.map(u=>'<option value="'+esc(u.email||u.name)+'">'+esc(u.name+(u.department?' · '+u.department:''))+'</option>').join('');}catch(e){$('#manager-error').textContent=M.error(e);}},250);};
    $('#add-manager').onsubmit=e=>{e.preventDefault();const u=managerOptions.get(q.value.trim());if(!u){$('#manager-error').textContent=t('请从搜索结果中选择用户','Choose a user from the search results');return;}changeManager({add:u.id});};
  }
  async function changeManager(body){
    if(busy||!M.manage(canRepo()))return;
    if(body.remove&&body.remove===A.user().id&&!A.canManage()&&!confirm(t('退出后你将不能再管理这个仓库，确定吗？','After leaving you can no longer manage this repository. Continue?')))return;
    busy=true;
    try{repo=await API.request('/api/admin/v1/repo/managers?repo='+enc,{method:'POST',headers:{'If-Match':'"'+repo.revision+'"'},body});managerOptions=new Map();A.toast(t('管理员已更新','Managers updated'));}
    catch(e){A.toast(M.error(e),'bad');if(e.status===412){try{await load(true);}catch(_){}}}
    finally{busy=false;render();}
  }

  function versions(){
    const all=(repo.versions||[]).slice().sort((a,b)=>Date.parse(b.committer_time)-Date.parse(a.committer_time)), heads=new Set(Object.values(repo.heads||{})), live=repo.enabled&&!repo.deleted, jobs=R.jobs(repo);
    const list=all.slice(0,versionLimit).map(v=>{
      const running=jobs.find(j=>j.kind==='index'&&j.commit===v.commit&&M.active(j)), failed=!running&&!R.indexed(v)&&jobs.find(j=>j.commit===v.commit&&j.state==='failed');
      const state=running?A.status(running.state):R.indexed(v)?A.status('ready'):failed?A.status('failed'):'<span class="text-[13px] text-muted">'+t('未准备','Not prepared')+'</span>';
      const action=R.indexed(v)?'<a class="'+act+'" href="'+codeHref(v.commit)+'">'+t('阅读','Browse')+'</a>':running||!live?'<span class="w-10"></span>':prepareButton(v.commit,t('准备','Prepare'));
      return '<div class="row-hover flex items-center gap-x-3 rounded-control px-3 py-2.5 text-[14px] sm:gap-x-6">'+
        '<span class="flex w-[7.5rem] shrink-0 items-center gap-2 sm:w-44"><button class="copy-sha font-mono text-[13px]" data-sha="'+esc(v.commit)+'" title="'+esc(v.commit)+'">'+esc(A.short(v.commit))+'</button>'+(heads.has(v.commit)?'<span class="rounded-[5px] bg-ink/[0.06] px-1.5 text-[11.5px] text-muted">'+t('最新','latest')+'</span>':'')+'</span>'+
        '<span class="w-14 shrink-0 text-[13px] text-muted sm:w-20">'+esc(ago(v.committer_time))+'</span>'+
        '<span class="min-w-0 flex-1">'+state+'</span>'+action+'</div>';
    });
    const n=all.length, pol=repo.policy;
    const sum=pol.days?t('最近 '+pol.days+' 天的提交，共 '+n+' 个',n+' commits from the last '+pol.days+' days'):t('最近 '+pol.count+' 个提交，共 '+n+' 个','The latest '+pol.count+' commits, '+n+' recorded');
    return '<div><p class="text-[14px] text-muted">'+sum+'</p>'+
      (n?'<div class="-mx-3 mt-4">'+list.join('')+'</div>':'<p class="mt-4 text-[14px] text-muted">'+t('还没有版本，检查更新后会出现在这里','No versions yet. They appear here after an update check')+'</p>')+
      (n>versionLimit?'<button id="more-versions" class="mt-3 text-[13px] text-muted hover:text-ink">'+t('仅显示最近 '+versionLimit+' 个 · 再显示一些','Showing the latest '+versionLimit+' · show more')+'</button>':'')+'</div>';
  }

  // Steps: a numbered rail. Done is ink, the current stage is live or danger, the rest is muted.
  function jobs(){
    const js=R.jobs(repo);
    const checks=Object.entries(repo.sync_checks||{}).map(([group,c])=>'<p class="text-[13px] text-muted">'+(group?esc(group)+' · ':'')+t('最近检查 ','Last checked ')+esc(A.clock(c.checked_at))+' · '+(c.error?esc(API.jobError({error:c.error}))+API.credentialLink(c.error):c.no_changes?t('版本未变化，无需索引','No version changes; indexing skipped'):t('检查完成','Check completed'))+(c.unchanged_count>1?t(' · 连续 '+c.unchanged_count+' 次无变化',' · '+c.unchanged_count+' consecutive unchanged checks'):'')+'</p>').join('');
    const failures=(repo.job_failures||[]).filter(f=>Date.now()-Date.parse(f.time)<7*86400000);
    const history=failures.length?'<details class="mb-8 rounded-doc bg-sand p-4"><summary class="cursor-pointer text-[14px]">'+t('历史任务失败摘要（'+failures.length+' 条）','Historical task failures ('+failures.length+')')+'</summary><p class="mt-3 text-[13px] text-muted">'+t('保留最近 7 天，最多 128 条；独立于任务队列。历史失败不代表当前状态。','Last 7 days, up to 128 records; separate from the task queue. Historical failures do not describe current health.')+'</p><div class="mt-4 max-h-80 overflow-auto space-y-4">'+failures.map(f=>'<div class="text-[13px] break-all"><div>'+esc(M.time(f.time))+' · '+esc(f.kind)+' · '+esc(f.group||'')+'</div><div class="font-mono">'+esc(f.code)+' · '+esc(f.commit||'—')+'</div><div class="text-muted">'+esc(f.job_id)+t(' · 尝试 '+f.attempt+' 次',' · '+f.attempt+' attempts')+'</div></div>').join('')+'</div></details>':'';
    const summary=(checks?'<div class="mb-8 space-y-2">'+checks+'</div>':'')+history+readerAudit();
    if(!js.length)return summary+ '<p class="text-[14px] text-muted">'+t('暂无保留的任务。终态任务会自动清理；失败摘要另保留最近 7 天最多 128 条。','No retained jobs. Terminal jobs are automatically cleaned up; failure summaries retain the last 7 days, up to 128 records.')+'</p>';
    const live=repo.enabled&&!repo.deleted;
    const rest=js.length-jobLimit;
    return summary+'<div class="space-y-12">'+js.slice(0,jobLimit).map(j=>{
      const stages=[['queued',t('排队','queue')],['starting',t('开始','start')],['preparing',jobName(j)],['complete',t('完成','done')]];
      const stage=j.stage==='recovery'?'starting':j.stage==='indexing'||j.stage==='downloading'?'preparing':j.stage, at=Math.max(0,stages.findIndex(s=>s[0]===stage)), ok=j.state==='succeeded';
      const rail=stages.map((s,i)=>{
        const done=ok||i<at, cur=i===at&&!ok, bad=j.state==='failed'||j.state==='canceled'||j.state==='cancelled', warn=bad&&API.isAccess(j.error);
        const color=done?'text-ink':cur?(warn?'text-warn':bad?'text-danger':'text-live'):'text-muted/50', bar=done?'bg-ink/70':cur?(warn?'bg-warn':bad?'bg-danger':'bg-live'):'bg-ink/10';
        return '<div class="flex-1"><div class="h-[2px] rounded-full '+bar+(cur&&j.state==='running'?' dot-live':'')+'"></div><div class="mt-2 flex items-baseline gap-2 '+color+'"><span class="font-mono text-[11px]">0'+(i+1)+'</span><span class="text-[13.5px]">'+s[1]+'</span></div></div>';
      }).join('');
      const end=j.state==='queued'||j.state==='running'?Date.now():Date.parse(j.updated_at), took=span(end-Date.parse(j.created_at));
      const phase=j.state==='queued'?t('已等待 ','waiting '):j.state==='running'?t('已运行 ','running '):t('用时 ','took ');
      const when=t('创建 '+A.clock(j.created_at),'created '+A.clock(j.created_at))+(took?' · '+phase+took:'')+(j.attempt>1?t(' · 第 '+j.attempt+' 次尝试',' · attempt '+j.attempt):'');
      const retry=(j.state==='failed'||j.state==='canceled'||j.state==='cancelled')&&live?' <button class="retry ml-2 inline-flex items-center gap-1 underline underline-offset-2 disabled:opacity-40" data-kind="'+esc(retryKind(j))+'" data-group="'+esc(j.group||'')+'" data-commit="'+esc(j.commit||'')+'" title="'+esc(prepareTitle())+'" '+(busy?'disabled':'')+'>'+prepareLabel(t('重新准备','Prepare again'))+'</button>':'';
      return '<article'+(jobRecoveredAt(j)?' class="opacity-60"':'')+'><div class="flex flex-wrap items-baseline gap-3"><span class="font-mono text-[13px]">'+esc(j.kind==='sync'?t('检查更新','Check updates'):jobName(j))+'</span>'+A.status(j.state==='failed'&&API.isAccess(j.error)?'blocked':j.state)+(j.group?'<span class="font-mono text-[12.5px] text-muted">'+esc(j.group)+'</span>':'')+(j.commit?'<span class="font-mono text-[12.5px] text-muted">'+esc(A.short(j.commit))+'</span>':'')+(j.kind!=='sync'&&j.source!=='automatic'?'<span class="text-[12.5px] text-muted">'+esc(jobOrigin(j))+'</span>':'')+'<span class="type-fig">'+esc(j.job_id)+'</span><span class="type-fig ml-auto">'+(canRepo()&&M.active(j)?'<button data-stop-job="'+esc(j.job_id)+'" class="mr-3 underline underline-offset-2 hover:text-ink disabled:opacity-40" '+(busy?'disabled':'')+'>'+t('停止','Stop')+'</button>':'')+when+'</span></div>'+
        '<div class="mt-4 flex gap-2">'+rail+'</div>'+(j.no_changes&&j.state==='succeeded'?'<p class="mt-3 text-[13px] text-muted">'+t('版本未变化，无需索引','No version changes; indexing skipped')+'</p>':'')+(j.kind!=='sync'&&M.indexTiming(j)?'<p class="mt-3 text-[13px] text-muted">'+esc(M.indexTiming(j))+'</p>':'')+
        (jobRecoveredAt(j)?'<p class="mt-3 text-[13px] text-muted">'+t('后续检查或任务已恢复 · ','Recovered by a later check or task · ')+esc(A.clock(jobRecoveredAt(j)))+t('；保留原失败记录','; original failure retained')+'</p>':'')+
        (j.error?'<p class="mt-4 break-words text-[14px]"><span class="'+API.tone(j.error)+'">'+esc(API.jobError(j))+'</span>'+API.credentialLink(j.error)+retry+'</p>':retry?'<p class="mt-4 text-[14px]">'+retry+'</p>':'')+'</article>';
    }).join('')+'</div>'+
      (rest>0?'<button id="more-jobs" type="button" class="-mx-3 mt-8 rounded-control px-3 py-2 text-[13.5px] text-muted hover:bg-sand hover:text-ink">'+t('加载更多（还有 '+rest+' 个）','Load more ('+rest+' more)')+'</button>':'');
  }

  function ensureDraft(){if(!draft)draft={branches:(repo.policy.branches||[]).slice(),defaultBranch:!!repo.policy.default_branch,publicRead:repo.public_read!==false,pending:'',kind:repo.policy.days?'days':'count',value:String(repo.policy.days||repo.policy.count),gitTimeout:String(repo.git_timeout_minutes||0),storageGiB:String((repo.max_storage_bytes||M.DEFAULT_STORAGE_BYTES)/1073741824),pins:(repo.pinned_commits||[]).join("\n"),syncInterval:repo.manual_updates?'manual':String(repo.sync_interval_minutes||M.DEFAULT_SYNC_INTERVAL_MINUTES),tags:(repo.tags||[]).slice(),skipGenerated:!repo.index_generated,indexSymlinks:repo.index_symlinks!==false,pathState:{groups:repo.path_groups||[]}};}
  function settings(){
    if(repo.deleted)return '<p class="text-[14px] text-muted">'+t('仓库已标记删除，无法修改设置。请在「管理」里重试永久删除','This repository is marked for deletion and cannot be edited. Retry permanent deletion from Manage')+'</p>';
    const can=A.user()&&canRepo(), k=keep(repo.policy);
    // Without management permission the settings are not shown at all.
    if(!can)return '<div class="field flex flex-col items-start gap-3 p-6 text-[14px]"><span class="inline-flex items-center gap-1.5 rounded bg-ink/[0.06] px-2 py-1 text-[13px] text-muted">'+A.ICON.lock+t('无权限','No permission')+'</span><p class="text-muted">'+(A.user()?t('只有仓库管理员和站点管理员可以查看和修改设置。你可以浏览这个仓库的内容。','Only repository managers and site administrators can view and change settings. You can browse this repository\'s content.'):t('登录后，仓库管理员和站点管理员可以查看和修改设置。','Repository managers and site administrators can view and change settings after signing in.'))+'</p>'+(A.user()?'':'<button id="policy-login" class="inline-flex items-center gap-1.5 '+btn2+'">'+A.ICON.lock+t('登录','Sign in')+'</button>')+'</div>';
    ensureDraft();
    const inp='mt-2 rounded-control bg-ink/[0.04] px-3 py-2 font-mono text-[13.5px] outline-none ring-1 ring-transparent focus:ring-ink/20';
    return '<div class="grid gap-6 lg:grid-cols-[minmax(0,1fr)_280px]">'+
      '<form id="policy-form" novalidate class="field space-y-6 p-5 text-[14px]">'+
        '<div><span class="text-muted">'+t('索引模式','Indexing mode')+'</span><p class="mt-2">'+M.indexModeLabel(repo.index_mode)+'</p></div>'+
        (repo.index_mode==='monorepo'?'<div><label for="ppaths">'+t('监听路径与分组','Watched paths and groups')+'</label><input id="ppaths"></div>':'')+
        '<div><label for="pbranches">'+t('监听分支，最多8个','Watched branches, up to 8')+'</label><input id="pbranches"></div>'+
        '<div><label for="ptags">'+t('标签（可选，回车添加）','Tags (optional; Enter to add)')+'</label><input id="ptags"></div>'+
        '<div class="flex flex-col gap-6 sm:flex-row sm:items-start sm:gap-10"><label class="block"><span>'+t('保留','Retention')+'</span><span class="ml-2 text-[13px] text-muted">'+t('未固定的过期快照会自动回收','Unpinned expired snapshots are collected')+'</span><div class="flex items-center gap-2"><input id="pvalue" required type="number" min="1" max="'+(draft.kind==='days'?365:4096)+'" class="'+inp+' w-24" value="'+esc(draft.value)+'"><select id="pkind" class="mt-2 rounded-control bg-transparent py-2 text-muted hover:text-ink"><option value="days" '+(draft.kind==='days'?'selected':'')+'>'+t('天','days')+'</option><option value="count" '+(draft.kind==='count'?'selected':'')+'>'+t('个提交','commits')+'</option></select></div></label>'+
        ('<div class="shrink-0"><label for="psync-interval">'+t('同步间隔','Sync interval')+'</label><select id="psync-interval" class="'+inp+' block w-40 max-w-full">'+M.syncIntervalOptions(draft.syncInterval,A.canManage(),repo.sync_interval_minutes)+'</select>'+'</div>')+'<div><label for="pgit-timeout">'+t('Git 同步超时','Git sync timeout')+'</label><select id="pgit-timeout" class="'+inp+' block w-40 max-w-full">'+M.gitTimeoutOptions(draft.gitTimeout)+'</select></div></div>'+
 '<p class="text-[13px] text-muted">'+t('默认继承全局；用于 Git 拉取及文件对象补拉，新任务启动时生效。','Inherit global by default; used for Git fetching and object hydration when a new task starts.')+'</p>'+
        '<div><label for="pstorage">'+t('仓库容量预算（GiB）','Repository storage budget (GiB)')+'</label><input id="pstorage" type="number" min="1" max="10240" step="1" required class="'+inp+' block" value="'+esc(draft.storageGiB)+'"><p class="mt-2 text-muted">'+t('包含 Git、索引和任务临时文件；用满时先按先后释放未受保护的旧快照。','Includes Git, indexes and temporary job files; when it is full, the oldest unprotected snapshots are released first.')+'</p></div>'+
        '<div><label for="ppins">'+t('固定保留版本（每行一个完整 SHA）','Pinned snapshots (one full SHA per line)')+'</label><textarea id="ppins" rows="4" class="'+inp+' block w-full">'+esc(draft.pins)+'</textarea><p class="mt-2 text-muted">'+t('固定的版本不受保留策略和容量淘汰影响，只在此手动添加；准备版本不会自动固定。删除此处的 SHA 后，该版本重新受保留策略约束。','Pinned snapshots are never released by retention or capacity eviction and are only added here; preparing a commit does not pin it. Removing a SHA here returns it to ordinary retention.')+'</p></div>'+
        '<label class="flex items-center gap-2 text-muted"><input id="ppublic" type="checkbox" '+(draft.publicRead?'checked':'')+' class="accent-current">'+t('公开仓库：所有人可搜索和查看；取消后不公开，登录或持有有效 Token 可查看，只有仓库管理员和站点管理员可修改','Public repository: anyone can search and view it. When cleared it is not public: viewable after signing in or with a valid token; only repository managers and site administrators can change it')+'</label>'+
        '<label class="flex items-start gap-2 text-muted"><input id="pskip-generated" type="checkbox" '+(draft.skipGenerated?'checked':'')+' class="mt-1 accent-current"><span>'+t('不为压缩的 JS/CSS 和 source map 建立索引','Leave minified JS/CSS and source maps out of the index')+'<span class="mt-0.5 block text-[13px]">'+t('平均行长超过 110 字节的 .js/.css 与 .map 文件不可搜索，仍可直接查看；lock 文件不受影响。下次建立索引时生效','.js/.css files averaging over 110 bytes per line and .map files are not searchable but can still be viewed; lock files are unaffected. Applies from the next index build')+'</span></span></label>'+
        '<label class="flex items-start gap-2 text-muted"><input id="pindex-symlinks" type="checkbox" '+(draft.indexSymlinks?'checked':'')+' class="mt-1 accent-current"><span>'+t('索引仓库内软链目标','Index repository symlink targets')+'<span class="mt-0.5 block text-[13px]">'+t('下次建立索引时生效；现有索引不重建。只跟随同一提交内的仓库路径','Applies to future builds; existing indexes stay unchanged. Follows repository paths at the same commit only')+'</span></span></label>'+
        '<p id="policy-error" role="alert" class="text-[13px] text-danger empty:hidden"></p>'+
        '<div class="flex items-center gap-3"><button id="save" type="submit" class="rounded-control bg-ink px-3 py-1.5 text-[13.5px] font-medium text-paper disabled:opacity-40">'+t('保存','Save')+'</button><span id="impact-state" class="text-[12.5px] text-muted"></span></div>'+
      '</form>'+
      '<div id="impact" class="rounded-surface bg-ink/[0.03] p-5 text-[13.5px] text-muted lg:sticky lg:top-20 lg:self-start">'+t('正在评估影响…','Assessing the impact…')+'</div>'+
    '</div>';
  }
  function capture(){if(!$('#pbranches')||!branchInput)return;draft={...branchInput.snapshot(),publicRead:$('#ppublic').checked,kind:$('#pkind').value,value:$('#pvalue').value,gitTimeout:$('#pgit-timeout').value,storageGiB:$('#pstorage').value,pins:$('#ppins').value,syncInterval:$('#psync-interval').value,tags:tagInput?tagInput.value():(draft?.tags||[]),skipGenerated:$('#pskip-generated').checked,indexSymlinks:$('#pindex-symlinks').checked,pathState:pathInput?pathInput.snapshot():draft?.pathState};}
  // An unset budget follows the service default; it is only sent once changed.
  function storageBytes(){const n=Number(draft.storageGiB)*1073741824;return !repo.max_storage_bytes&&n===M.DEFAULT_STORAGE_BYTES?undefined:n;}
  // The settings a save replaces; synchronization checks change other fields.
  function settingsOf(r){return JSON.stringify([r.policy,r.public_read,r.max_storage_bytes,r.pinned_commits,r.git_timeout_minutes,r.sync_interval_minutes,r.manual_updates,r.tags,r.index_generated,r.index_symlinks,r.enabled,r.deleted,r.index_mode,r.path_groups]);}
  function target(){const branches=branchInput.value(),groups=pathInput?.value();capture();return {policy:M.policy(branches,draft.kind,draft.value,branchInput.usesDefault()),public_read:draft.publicRead,max_storage_bytes:storageBytes(),pinned_commits:draft.pins.split(/\s+/).filter(Boolean),git_timeout_minutes:M.gitTimeout(draft.gitTimeout),sync_interval_minutes:draft.syncInterval==='manual'?(repo.sync_interval_minutes||M.DEFAULT_SYNC_INTERVAL_MINUTES):M.syncInterval(draft.syncInterval),manual_updates:draft.syncInterval==='manual',tags:draft.tags,index_generated:!draft.skipGenerated,index_symlinks:draft.indexSymlinks,enabled:repo.enabled,deleted:repo.deleted,...(groups?{path_groups:groups}:{})};}
  // The impact is assessed automatically shortly after each change; Save
  // assesses first when the latest change is not assessed yet.
  let assessTimer=null,assessSeq=0;
  function invalidate(){capture();preview=null;if($('#policy-error'))$('#policy-error').textContent='';if($('#impact-state'))$('#impact-state').textContent=t('评估影响中…','Assessing impact…');clearTimeout(assessTimer);assessTimer=setTimeout(()=>assess(false),400);}
  function policyError(msg){const el=$('#policy-error');if(!el)return;el.textContent=msg;if(msg)el.scrollIntoView({block:'nearest',behavior:'smooth'});if($('#impact-state'))$('#impact-state').textContent='';}
  function warningLines(v){return (v.warnings||[]).map(w=>'<p class="mt-3 text-warn">'+esc(w.code==='SYNC_INTERVAL_RAISED'?t('只有站点管理员可以设置小于 30 分钟的同步间隔，保存时将按 30 分钟设置','Only site administrators can sync more often than every 30 minutes; it will be saved as 30 minutes'):w.message)+'</p>').join('');}
  function impact(v,body){
    const cur=repo.policy,next=body.policy,n=v.retained_versions;
    const samePolicy=!!cur.default_branch===!!next.default_branch&&JSON.stringify(cur.branches)===JSON.stringify(next.branches)&&(cur.days||0)===(next.days||0)&&(cur.count||0)===(next.count||0);
    const pathsChanged=repo.index_mode==='monorepo'&&JSON.stringify(repo.path_groups||[])!==JSON.stringify(body.path_groups||[]);
    const timeoutChanged=(repo.git_timeout_minutes||0)!==body.git_timeout_minutes;
    const storageChanged=(repo.max_storage_bytes||M.DEFAULT_STORAGE_BYTES)!==(body.max_storage_bytes||M.DEFAULT_STORAGE_BYTES);
    const pinsChanged=JSON.stringify(repo.pinned_commits||[])!==JSON.stringify(body.pinned_commits);
    const manualChanged=!!repo.manual_updates!==body.manual_updates;
    const intervalChanged=!body.manual_updates&&(repo.sync_interval_minutes||M.DEFAULT_SYNC_INTERVAL_MINUTES)!==body.sync_interval_minutes;
    const tagsChanged=JSON.stringify(repo.tags||[])!==JSON.stringify(body.tags);
    const shrink=cur.days&&next.days?next.days<cur.days:cur.count&&next.count?next.count<cur.count:!samePolicy;
    const lines=[t('现有 '+n+' 个版本',n+' versions now')];
    const visibilityChanged=(repo.public_read!==false)!==body.public_read;
    if(visibilityChanged)lines.push(t(body.public_read?'设为公开仓库，所有人可搜索和查看':'设为不公开，登录或持有有效 Token 可查看',body.public_read?'Make public: anyone can search and view it':'Make not public: viewable after signing in or with a valid token'));
    const symlinksChanged=(repo.index_symlinks!==false)!==body.index_symlinks;
    if(symlinksChanged)lines.push(t(body.index_symlinks?'新索引将包含仓库内软链目标':'新索引不再展开软链目标',body.index_symlinks?'New indexes will include repository symlink targets':'New indexes will not expand symlink targets')+t('；现有版本保持不变','; existing versions stay unchanged'));
    const generatedChanged=!!repo.index_generated!==body.index_generated;
    if(generatedChanged)lines.push(t(body.index_generated?'压缩文件与 source map 将建立索引':'压缩文件与 source map 不再建立索引',body.index_generated?'Minified files and source maps will be indexed':'Minified files and source maps will no longer be indexed')+t('，下次建立索引时生效，现有版本保持可查','; applies from the next index build, existing versions stay searchable'));
    if(timeoutChanged)lines.push(t('Git 同步超时改为 ','Git sync timeout changes to ')+M.gitTimeoutLabel(body.git_timeout_minutes)+t('；新任务生效，现有索引与进行中的任务不变','; applies to new tasks, existing indexes and running tasks are unchanged'));
    if(storageChanged)lines.push(t('仓库容量预算改为 ','Repository storage budget changes to ')+M.bytes(body.max_storage_bytes));
    if(pinsChanged)lines.push(t('固定保留 '+body.pinned_commits.length+' 个版本；取消固定的版本在下次成功同步时按策略过期','Pin '+body.pinned_commits.length+' snapshots; released snapshots expire by policy at the next successful sync'));
    if(tagsChanged)lines.push(body.tags.length?t('标签改为 ','Tags change to ')+esc(body.tags.join(', ')):t('清除全部标签','Remove all tags'));
    if(manualChanged)lines.push(body.manual_updates?'<span class="text-ink">'+t('改为不自动更新：推送与定时检查都不再触发，需要时手动检查更新','Switch to manual updates: neither pushes nor scheduled checks trigger updates; check for updates manually when needed')+'</span>':t('恢复自动更新，下次调度生效','Automatic updates resume on the next scheduling cycle'));
    if(!storageChanged&&!pinsChanged&&samePolicy&&!timeoutChanged&&!intervalChanged&&!manualChanged&&!tagsChanged&&!pathsChanged&&!visibilityChanged&&!generatedChanged&&!symlinksChanged)lines.push(t('没有变化','No change'));
    if(!samePolicy){
      if(!!cur.default_branch!==!!next.default_branch||JSON.stringify(cur.branches)!==JSON.stringify(next.branches))lines.push('<span class="text-ink">'+t('监听分支变化，需要重新同步','Branches change; a new sync is needed')+'</span>');
      lines.push(shrink?'<span class="text-ink">'+t('下次成功同步后，超出范围且未固定的版本不再可查','After the next successful sync, unpinned versions outside the window stop being searchable')+'</span>':t('更早的提交在需要时准备','Older commits are prepared when needed'));
      lines.push(t('进行中的准备任务会取消，保存后检查更新','Active preparation is canceled; check for updates after saving'));
    }
    if(pathsChanged)lines.push('<span class="text-ink">'+t('监听路径或分组变化，已有范围需要重新同步和索引；进行中的准备任务会取消','Watched paths or groups change. Scopes must be synchronized and indexed again; active preparation is canceled')+'</span>');
    if(intervalChanged){
      lines.push(t('同步间隔改为 ','Sync interval changes to ')+M.syncIntervalLabel(body.sync_interval_minutes));
      lines.push(t('下次调度生效','Takes effect on the next scheduling cycle'));
      if(samePolicy&&!pathsChanged)lines.push(t('现有版本保持可查，进行中的任务继续运行','Existing versions stay searchable; active jobs continue running'));
    }
    return '<div class="font-medium text-ink">'+t('保存后','After saving')+'</div><ul class="mt-2 space-y-1.5">'+lines.map(x=>'<li>'+x+'</li>').join('')+'</ul>';
  }
  async function assess(report){
    if(!M.manage(canRepo())||!$('#policy-form'))return null;
    let body;try{body=target();}catch(e){preview=null;if(report)policyError(e.message);else{$('#impact-state').textContent='';$('#impact').innerHTML='<span class="text-danger">'+esc(e.message)+'</span>';}return null;}
    if(preview&&JSON.stringify(preview.body)===JSON.stringify(body))return preview;
    const seq=++assessSeq;
    try{
      const v=await API.request('/api/admin/v1/repo/preview?repo='+enc,{method:'POST',body});
      if(seq!==assessSeq)return null; // a newer change is being assessed
      if(v.revision!==repo.revision){
        // Synchronization checks also move the revision; only a change of the settings themselves is a conflict.
        const fresh=await API.repo(name);if(seq!==assessSeq)return null;
        if(settingsOf(fresh)!==settingsOf(repo)){await load(true);throw Object.assign(new Error(t('仓库刚被修改过，输入已保留，请重新保存','The repository just changed; your input is kept. Save again')),{code:'REVISION_CONFLICT',status:412});}
        repo=fresh;
      }
      preview={body,value:v};
      $('#impact').innerHTML=impact(v,body)+warningLines(v);$('#impact-state').textContent='';
      return preview;
    }catch(e){if(seq===assessSeq){preview=null;if(report)policyError(M.error(e));else{$('#impact-state').textContent='';$('#impact').innerHTML='<span class="text-danger">'+esc(M.error(e))+'</span>';}}return null;}
  }
  async function savePolicy(e){e.preventDefault();if(busy||!M.manage(canRepo()))return;clearTimeout(assessTimer);busy=true;$('#save').disabled=true;policyError('');
    try{
      // Always save against a fresh preview: an earlier one may predate a synchronization check.
      let saved;
      for(let attempt=0;;attempt++){
        preview=null;const p=await assess(true);if(!p)return;
        try{saved=await API.request(endpoint,{method:'PATCH',headers:{'If-Match':'"'+p.value.revision+'"'},body:{...p.body,preview:p.value.preview}});break;}
        catch(err){if(err.status!==412||attempt>0)throw err;}
      }
      repo=saved;preview=null;draft=null;
      A.toast((saved.warnings||[]).length?t('设置已保存；同步间隔按 30 分钟设置','Settings saved; the sync interval is 30 minutes'):t('设置已保存','Settings saved'),(saved.warnings||[]).length?'bad':undefined);render();
    }catch(e){preview=null;if(e.status===412){try{await load(true);}catch(_){}}policyError(M.error(e)+(e.status===412?t('；输入已保留，请重新保存','; input kept, save again'):''));}
    finally{busy=false;if($('#save'))$('#save').disabled=false;if(repo)header();}}
  async function prepare(kind,commit='',group=''){
    if(busy)return;if(!canPrepare()){M.manage(canRepo());return;}busy=true;render();const body={kind,commit,...(group?{group}:{})};
    try{
      const result=await API.request('/api/admin/v1/repo/prepare?repo='+enc,{method:'POST',body,headers:{'Idempotency-Key':keys.get(body)}}),jobs=M.jobReceipts(result);
      keys.done(body);A.toast(jobs.length>1?t(jobs.length+' 个分组任务已登记',jobs.length+' group jobs registered'):kind==='sync'?t('已开始检查更新','Checking for updates'):t('已开始准备','Preparation started'),jobs.some(j=>j.state==='failed')?'bad':undefined);
      tab='jobs';p.set('tab',tab);history.replaceState(null,'',location.pathname+'?'+p);await load(true);
    }catch(e){$('#load-error').textContent=M.error(e);}finally{busy=false;render();}
  }

  function confirm(kind){
    if(busy||repo.deleted||kind!=='toggle'||!M.manage(canRepo()))return;
    const d=$('#confirm'),enable=!repo.enabled;
    const title=t(enable?'启用仓库':'停用仓库',enable?'Enable repository':'Disable repository');
    const msg=t(enable?'启用后恢复搜索和更新':'停用后不再接受新的搜索和更新，已有数据保留',enable?'Search and updates resume':'Search and updates stop. Existing data is kept');
    d.style.width='min(92vw, 480px)';d.removeAttribute('aria-labelledby');
    d.innerHTML='<form id="confirm-form"><div class="px-6 pt-6"><h2 class="font-display text-[18px] font-medium">'+title+'</h2><p class="mt-2 text-[14px] text-muted">'+msg+'</p><p id="confirm-error" role="alert" class="mt-2 text-[13px] text-danger empty:hidden"></p></div><div class="flex justify-end gap-2 px-6 pb-6 pt-5"><button id="cancel-confirm" type="button" class="rounded-control px-3 py-1.5 text-[13.5px] text-muted hover:bg-sand">'+t('取消','Cancel')+'</button><button id="cok" type="submit" class="rounded-control bg-ink px-3 py-1.5 text-[13.5px] font-medium text-paper disabled:opacity-40">'+t('确认','Confirm')+'</button></div></form>';
    d.showModal();$('#cancel-confirm').onclick=()=>{if(!busy)d.close();};d.oncancel=e=>{if(busy)e.preventDefault();};
    $('#confirm-form').onsubmit=async e=>{
      e.preventDefault();if(busy)return;busy=true;$('#cok').disabled=true;$('#confirm-error').textContent='';
      try{
        const body={policy:repo.policy,sync_interval_minutes:repo.sync_interval_minutes||M.DEFAULT_SYNC_INTERVAL_MINUTES,enabled:enable,deleted:false};
        const v=await API.request('/api/admin/v1/repo/preview?repo='+enc,{method:'POST',body});
        if(v.revision!==repo.revision)throw Object.assign(new Error(t('仓库刚被修改过，请重新确认','The repository just changed; confirm again')),{code:'REVISION_CONFLICT',status:412});
        repo=await API.request(endpoint,{method:'PATCH',headers:{'If-Match':'"'+v.revision+'"'},body:{...body,preview:v.preview}});preview=null;d.close();render();A.toast(t('已更新','Updated'));
      }catch(e){$('#confirm-error').textContent=M.error(e);if(e.status===412){await load(true);$('#confirm-error').textContent=M.error(e)+t('；已刷新，请重新确认','; refreshed, confirm again');}}
      finally{busy=false;$('#cok').disabled=false;if(repo)header();}
    };
  }

  async function stopJob(button){
    if(busy||!M.manage(canRepo()))return;
    busy=true;button.disabled=true;
    try{await API.request('/api/admin/v1/repo/jobs/cancel?repo='+enc,{method:'POST',body:{job_id:button.dataset.stopJob}});A.toast(t('已停止任务','Task stopped'));await load(true);}
    catch(e){A.toast(M.error(e),'bad');}
    finally{busy=false;render();}
  }
  // One QueryErrorList per page view, moved into the tab on each render so polling does not refetch it.
  let errorsEl=null;
  function mountErrors(){
    if(!errorsEl){errorsEl=document.createElement('div');QueryErrorList.mount(errorsEl,{endpoint:'/api/admin/v1/repo/query-errors',repo:name,onOpen:openError});}
    $('#repo-errors').replaceWith(errorsEl);
  }
  // Steps of a slow, canceled or timed-out query, as on the site's error log.
  function stepsHTML(x){
    const stages=window.QueryErrorModel.stages(x);
    if(!stages.length)return '';
    return '<p class="mt-4 text-[13px] text-muted">'+t('耗时分布','Time by step')+(Number.isSafeInteger(x.total_ms)?t('（含鉴权共 ',' (total including authentication ')+A.esc(String(x.total_ms))+' ms'+t('）',')'):'')+'</p><dl class="mt-1 grid grid-cols-[140px_1fr] gap-x-4 gap-y-1 font-mono text-[12.5px]">'+stages.map(s=>'<dt class="text-muted">'+A.esc(s.name)+(s.count>1?' ×'+A.esc(String(s.count)):'')+'</dt><dd>'+A.esc(String(s.ms))+' ms'+(s.final?t(' · 结束于此步',' · ended here'):'')+'</dd>').join('')+'</dl>';
  }
  async function openError(e){
    let d=document.getElementById('repo-error-detail');
    if(!d){d=document.createElement('dialog');d.id='repo-error-detail';d.className='lift w-[min(92vw,640px)] rounded-float bg-card p-6 text-ink backdrop:bg-ink/20 backdrop:backdrop-blur-sm';document.body.appendChild(d);d.onclick=ev=>{if(ev.target===d)d.close();};}
    d.innerHTML='<p class="text-[14px] text-muted">'+t('正在读取…','Loading…')+'</p>';d.showModal();
    try{
      const x=await API.request('/api/admin/v1/repo/query-errors?repo='+enc+'&id='+encodeURIComponent(e.id));
      let ctx=x.context||'';try{ctx=JSON.stringify(JSON.parse(ctx),null,2);}catch(_){}
      const row=(k,v)=>v===undefined||v===''?'':'<dt class="text-muted">'+k+'</dt><dd class="break-all font-mono text-[12.5px]">'+A.esc(String(v))+'</dd>';
      d.innerHTML='<div class="flex items-start justify-between gap-4"><h2 class="font-display text-[20px] font-medium">'+t('错误详情','Error details')+'</h2><button type="button" data-close class="rounded-control px-3 py-1.5 text-[13px] text-muted hover:bg-sand hover:text-ink">'+t('关闭','Close')+'</button></div>'+
        '<p class="mt-2 text-[13px] text-muted">'+t('这是一次历史失败，不代表仓库当前不可查询。','A historical failure, not the current repository health.')+'</p>'+
        '<p class="mt-4 font-mono text-[13px] '+(x.level==='warning'?'text-warn':'text-danger')+'">'+A.esc(x.code||'')+(x.level==='warning'?t(' · 警告',' · warning'):'')+'</p><p class="mt-1 break-words text-[14px]">'+A.esc(x.message||'')+'</p>'+
        '<dl class="mt-4 grid grid-cols-[96px_1fr] gap-x-4 gap-y-1.5 text-[13px]">'+row(t('时间','Time'),new Date(x.time).toLocaleString())+row(t('操作','Operation'),x.operation)+row(t('协议','Transport'),x.transport)+row(t('调用身份','Actor'),x.actor)+row(t('耗时','Duration'),x.duration_ms+' ms')+row('Request ID',x.request_id)+row(t('实例','Instance'),x.instance)+row(t('日志 ID','Log ID'),x.id)+'</dl>'+
        stepsHTML(x)+
        (x.suggested_query?'<p class="mt-4 text-[13px] text-muted">'+t('建议查询','Suggested query')+'</p><pre class="mt-1 whitespace-pre-wrap break-all rounded-control bg-ink/[0.04] p-3 text-[12px]">'+A.esc(x.suggested_query)+'</pre>':'')+
        (ctx?'<p class="mt-4 text-[13px] text-muted">'+t('请求上下文','Request context')+'</p><pre class="mt-1 max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-control bg-ink/[0.04] p-3 text-[12px]">'+A.esc(ctx)+'</pre>':'');
      d.querySelector('[data-close]').onclick=()=>d.close();
    }catch(err){d.innerHTML='<p class="text-[14px] text-danger">'+A.esc(M.error(err))+'</p>';}
  }
  function render(){
    if(!repo)return;header();$('#panel').innerHTML=({overview,versions,jobs,plugins:()=>'<div id="repo-plugins"></div>',errors:()=>'<div id="repo-errors"></div>',policy:settings})[tab]();
    if(tab==='errors')mountErrors();A.bindAppInstallTags($('#panel'),()=>load(true));branchInput=null;pathInput=null;tagInput=null;
    if(tab==='plugins')RepoPlugins.mount($('#repo-plugins'),repo);
    document.querySelectorAll('[data-stop-job]').forEach(b=>b.onclick=()=>stopJob(b));
    bindManagers();
    document.querySelectorAll('[data-prepare]').forEach(b=>b.onclick=()=>prepare('index',b.dataset.prepare,b.dataset.group));
    document.querySelectorAll('.retry').forEach(b=>b.onclick=()=>prepare(b.dataset.kind,b.dataset.commit,b.dataset.group));
    document.querySelectorAll('[data-group-sync]').forEach(b=>b.onclick=()=>prepare('sync','',b.dataset.groupSync));
    document.querySelectorAll('.copy-sha').forEach(b=>b.onclick=()=>A.copy(b.dataset.sha,t('已复制完整 SHA','Full SHA copied')));
    document.querySelectorAll('[data-goto]').forEach(b=>b.onclick=()=>setTab(b.dataset.goto));
    if($('#more-versions'))$('#more-versions').onclick=()=>{versionLimit+=50;render();};
    if($('#more-jobs'))$('#more-jobs').onclick=()=>{jobLimit+=JOB_PAGE;render();};
    if($('#policy-login'))$('#policy-login').onclick=()=>M.manage(canRepo());
    if($('#policy-form')){branchInput=BranchInput.mount($('#pbranches'),{...draft,onChange:invalidate});tagInput=TagInput.mount($('#ptags'),{tags:draft.tags,suggest:managedTags,onChange:invalidate});if($('#ppaths'))pathInput=PathInput.mount($('#ppaths'),{...draft.pathState,onChange:invalidate});$('#policy-form').onsubmit=savePolicy;['#pstorage','#ppins','#pvalue','#pkind','#pgit-timeout','#psync-interval','#ppublic','#pskip-generated','#pindex-symlinks'].forEach(s=>{if($(s))$(s).oninput=()=>{invalidate();$('#pvalue').max=$('#pkind').value==='days'?365:4096;};});assess(false);}
  }
  // A non-public repository asks signed-out visitors to sign in, naming who can help.
  function showLoadError(e){const el=$('#load-error');
    if(e&&e.code==='REPOSITORY_SIGN_IN_REQUIRED'&&!A.user()){el.innerHTML='<span class="text-ink">'+esc(e.message||'')+'</span> <button id="repo-sign-in" class="ml-2 rounded-control bg-ink px-3 py-1 text-[13px] text-paper">'+t('登录','Sign in')+'</button>';$('#repo-sign-in').onclick=()=>A.requireLogin(location.pathname+location.search);return;}
    el.textContent=M.error(e);}
  async function load(force=false){if(loading||!name)return;if(!force&&(busy||tab==='policy'||$('#confirm').open||(document.activeElement&&document.activeElement.id==='manager-q')))return;loading=true;try{repo=await API.repo(name);$('#load-error').textContent='';render();}catch(e){showLoadError(e);throw e;}finally{loading=false;}}
  const poller=M.poll(()=>load(),15000,80);$('#sync').disabled=true;$('#search').classList.add('hidden');$('#sync').onclick=()=>prepare('sync');
  document.addEventListener('app:auth',()=>{if(repo)render();});
  document.addEventListener('langchange',()=>{if(tab==='policy')capture();render();});
  App.ready.then(async()=>{if(!name){$('#load-error').textContent=t('缺少仓库名称，请从仓库列表进入','Repository name missing. Open this page from the repository list');$('#sync').disabled=true;$('#search').classList.add('hidden');return;}try{await load(true);}catch(_){}setTimeout(()=>poller.refresh(),15000);});
})();
