(function(){
 'use strict';
 const A=App,t=A.t,esc=A.esc;
 const INPUT='mt-2 block w-full rounded-control bg-ink/[0.04] px-3 py-2 outline-none ring-1 ring-transparent focus:ring-ink/20 read-only:opacity-60';
 const HELP='mt-1 block text-[13px] text-muted';
 const PRIMARY='rounded-control bg-ink px-3.5 py-1.5 text-[13px] text-paper disabled:opacity-40';
 const QUIET='rounded-control px-3 py-1.5 text-[13px] text-muted hover:bg-ink/[0.05] disabled:opacity-40';
 const ACTIONS='<div class="flex flex-wrap items-center gap-3 border-t rule pt-4"><p data-status role="status" class="mr-auto min-w-0 break-all text-[13px] text-muted"></p>';
 // One card per code source: where repositories are fetched from, then the token used to fetch them.
 document.querySelectorAll('[data-code-credentials]').forEach(panel=>{
  const global=panel.dataset.codeCredentials==='global';
  const endpoint=global?'/api/admin/settings/code-credentials':'/auth/code-credentials';
  let state=null,sources=[],section=null,settingsAll=null,tab='',scrolled=false;
  const box=panel.querySelector('.credential-forms');
  function tokenStatus(v,source){
   if(!v.configured)return source?.anonymous?t('未配置 · 公开仓库可匿名拉取','Not configured · public repositories are fetched anonymously'):t('未配置','Not configured');
   const labels={unreadable:['无法解密，请重新填写令牌','Cannot decrypt; enter a new token'],ready:['已配置','Configured'],expired:['已过期，请更新','Expired; update required'],expiring:['将在 7 天内过期，请更新','Expires within 7 days; update required'],invalid:['认证失败，请更新','Authentication rejected; update required']};
   const text=labels[v.state]||labels.ready;
   return t(text[0],text[1])+(!v.expires_at?t(' · 未填写过期时间',' · No expiry provided'):'')+(v.source==='environment'?t(' · 来自部署环境变量',' · From the deployment environment'):'');
  }
  function statusClass(v){return ['expired','invalid','unreadable'].includes(v.state)?'text-danger':v.state==='expiring'?'text-warn':'text-muted';}
  function hostLine(source){
   if(source.host)return t('从 ','Fetches from ')+source.host+t(' 拉取代码','');
   return global&&source.editable?t('尚未填写主机；填写后才能登记这个代码源的仓库','No host yet; set one before registering repositories from this source'):t('管理员尚未配置主机，暂不能登记这个代码源的仓库','An administrator has not configured a host; repositories cannot use this source yet');
  }
  function tokenHelp(source){
   const scope=global?t('登记人没有可用的个人令牌时使用。','Used when the registering user has no working personal token.'):t('你登记的仓库优先使用；未配置、过期或认证失败时改用管理员配置的全局令牌。','Used first for repositories you register; the global token is used when this one is missing, expired or rejected.');
   return (source.anonymous?t('公开仓库不需要令牌；读取私有仓库或避免匿名限流时填写只读令牌。','Public repositories need no token; add a read-only token for private repositories or to avoid anonymous rate limits.'):t('读取仓库需要令牌。','Fetching repositories requires a token.'))+t('',' ')+scope;
  }
  function field(name,label,value,placeholder,help,extra){
   return '<label class="block text-[14px]">'+label+'<span class="'+HELP+'">'+help+'</span><input name="'+name+'" '+(extra||'')+' maxlength="200" value="'+esc(value)+'" placeholder="'+esc(placeholder)+'" class="'+INPUT+'"></label>';
  }
  // Connection fields of the editable source; fields set in the service configuration file stay read-only.
  function connection(source){
   if(!global||!source.editable||!section)return '';
   const locked=new Set(source.locked||[]),v=section.values||{};
   const managed=key=>t('由服务配置文件管理：','Managed by the service configuration file: ')+(source[key]||'');
   const one=(key,label,placeholder,help,extra)=>locked.has(key)?field(key,label,'',managed(key),help,(extra||'')+' readonly'):field(key,label,v[key]||'',placeholder,help,extra);
   return one('name',t('显示名称','Display name'),source.name,t('登记仓库时显示的名称；留空使用默认值','Shown when registering repositories; blank keeps the default'))
    +one('host',t('主机','Host'),source.host||t('例如 https://git.example.com','For example https://git.example.com'),t('代码托管的 HTTPS 地址；留空使用默认值，已有仓库登记在这个主机时不能修改','HTTPS address of the code host; blank keeps the default, and it cannot change while repositories use it'),'type="url" inputmode="url"')
    +one('username',t('HTTPS 用户名','HTTPS username'),source.username||'oauth2',t('Git 通过 HTTPS 拉取时与令牌一起发送的用户名，多数代码托管用 oauth2；留空使用默认值','Sent with the token when Git fetches over HTTPS; most hosts use oauth2; blank keeps the default'));
  }
  const CARD='field space-y-4 p-5 sm:p-6';
  const H4=(title,help)=>'<div><h4 class="text-[15px] font-medium">'+title+'</h4>'+(help?'<p class="mt-1 text-[13px] text-muted">'+help+'</p>':'')+'</div>';
  // GitHub proxy (system settings): for sites without direct GitHub access.
  // Applies only to GitHub repositories' Git commands; off by default.
  function proxyCard(){
   const p=global&&settingsAll?.sections?.github_proxy;
   if(!p)return '';
   const v=p.values||{};
   return '<div data-github-proxy class="'+CARD+'">'+H4(t('网络代理','Network proxy'),t('仅用于 GitHub 仓库的 Git 拉取（同步、建索引、登记检查），其他请求不经过代理。适用于不能直连 GitHub 的站点，例如 CN。','Used only for Git fetches of GitHub repositories (sync, indexing, registration checks); nothing else goes through it. For sites that cannot reach GitHub directly, such as CN.'))
    +'<label class="flex items-center gap-2 text-[14px]"><input type="checkbox" name="proxy_enabled" '+(v.enabled?'checked':'')+'>'+t('启用代理','Enable the proxy')+'</label>'
    +'<label class="block text-[14px]">'+t('代理设置','Proxy settings')+'<span class="'+HELP+'">'+t('每行一项：http_proxy、https_proxy、all_proxy 或 no_proxy=值；可带 export 前缀，# 开头为注释。','One per line: http_proxy, https_proxy, all_proxy or no_proxy=VALUE; an export prefix and # comments are allowed.')+'</span><textarea name="proxy_env" rows="5" spellcheck="false" class="'+INPUT+' font-mono text-[12.5px] leading-relaxed">'+esc(v.env||'')+'</textarea></label>'
    +'<p class="text-[13px] text-muted">'+t('建议同时在上方配置 GitHub 访问令牌：GitHub 可能拒绝来自共享出口 IP 的匿名 Git 请求。','Also set a GitHub access token above: GitHub may refuse anonymous Git requests from a shared egress IP.')+'</p>'
    +ACTIONS.replace('data-status','data-proxy-status')+'<button type="button" data-proxy-save class="'+PRIMARY+'">'+t('保存','Save')+'</button></div></div>';
  }
  function bindProxy(root){
   const card=root.querySelector('[data-github-proxy]');if(!card)return;
   card.querySelector('[data-proxy-save]').onclick=()=>busyRun(card,card.querySelector('[data-proxy-status]'),t('代理设置已保存','Proxy settings saved'),()=>API.request('/api/admin/settings/github_proxy',{method:'PATCH',body:{revision:settingsAll.sections.github_proxy.revision,values:{enabled:card.querySelector('[name=proxy_enabled]').checked,env:card.querySelector('[name=proxy_env]').value}}}));
  }
  function busyRun(card,status,done,work){status.textContent='';const buttons=[...card.querySelectorAll('button')];buttons.forEach(b=>b.disabled=true);return (async()=>{try{await work();await load();A.toast(done);}catch(e){status.textContent=e.message;buttons.forEach(b=>b.disabled=false);}})();}
  function sourceCard(source){
   const v=state[source.id]||{configured:false,revision:0},fields=connection(source);
   const head='<div><h3 class="text-[15px] font-medium">'+esc(source.name)+'</h3><p class="mt-1 break-all text-[13px] text-muted">'+esc(hostLine(source))+'</p></div>';
   const token='<label class="block text-[14px]">'+(global?t('全局访问令牌','Global access token'):t('个人访问令牌','Personal access token'))+'<span class="'+HELP+'">'+esc(tokenHelp(source))+'</span><input name="token" type="password" autocomplete="new-password" maxlength="4096" placeholder="'+esc(v.configured?t('已配置，留空保持不变','Configured; leave blank to keep'):t('未配置','Not configured'))+'" class="'+INPUT+'"></label>'
    +'<label class="block text-[14px]">'+t('令牌过期时间','Token expiry')+'<span class="'+HELP+'">'+(source.id==='github'?t('保存后自动从 GitHub 读取令牌的过期时间；不过期的令牌可留空。到期前 7 天提醒','Read from GitHub automatically after saving; leave empty for a token that does not expire. Warns 7 days before expiry'):t('可选，用于到期前 7 天提醒','Optional; used to warn 7 days before expiry'))+'</span><input name="expires" type="datetime-local" step="1" class="'+INPUT+'"></label>'
    +'<p class="text-[13px] '+statusClass(v)+'">'+esc(tokenStatus(v,source))+'</p>'
    +ACTIONS+'<button type="button" data-clear class="'+QUIET+'" '+(!v.configured?'disabled':'')+'>'+t('清除令牌','Clear token')+'</button><button type="submit" class="'+PRIMARY+'">'+t('保存','Save')+'</button></div>';
   return '<form data-source="'+esc(source.id)+'" class="'+CARD+'">'+head+(fields?fields+'<div class="border-t rule"></div>':'')+token+'</form>'+(source.id==='github'?proxyCard():'');
  }
  function retiredCard(kind){
   const v=state[kind];
   return '<form data-retired="'+esc(kind)+'" class="field space-y-4 p-5 sm:p-6"><div><h3 class="text-[15px] font-medium">'+esc(kind)+t(' 令牌（已退役类型）',' token (retired type)')+'</h3><p class="mt-1 text-[13px] text-muted">'+t('这个类型已不能登记新仓库，原来登记的仓库已归入对应的代码源，这个令牌不再用于拉取，可以清除。','This type can no longer register repositories and existing ones now belong to its replacement source. The token is no longer used for fetching and can be cleared.')+'</p></div>'
    +'<p class="text-[13px] '+statusClass(v)+'">'+esc(tokenStatus(v))+'</p>'
    +ACTIONS+'<button type="button" data-clear class="'+QUIET+'">'+t('清除','Clear')+'</button></div></form>';
  }
  function render(){
   if(!state)return;
   const retired=Object.keys(state).filter(id=>!sources.some(s=>s.id===id));
   // One tab per code source; retired token types stay below the tabs.
   if(!sources.some(x=>x.id===tab))tab=(sources[0]||{}).id;
   const tabs=sources.length>1?'<div role="tablist" class="flex gap-5 border-b rule text-[14px]">'+sources.map(x=>'<button type="button" role="tab" data-source-tab="'+esc(x.id)+'" aria-selected="'+(x.id===tab)+'" class="-mb-px pb-2 '+(x.id===tab?'border-b-[1.5px] border-current text-ink':'text-muted hover:text-ink')+'">'+esc(x.name)+'</button>').join('')+'</div>':'';
   const current=sources.find(x=>x.id===tab);
   box.innerHTML=tabs+(current?sourceCard(current):'')+retired.map(retiredCard).join('');
   box.querySelectorAll('[data-source-tab]').forEach(b=>b.onclick=()=>{tab=b.dataset.sourceTab;render();});
   box.querySelectorAll('form').forEach(f=>bind(f));
   bindProxy(box);
   // Links to a card's anchor land on it once it exists after loading.
   if(location.hash&&!scrolled){const el=document.getElementById(location.hash.slice(1));if(el){scrolled=true;el.scrollIntoView({block:'start'});}}
  }
  function localExpiry(iso){if(!iso)return '';const d=new Date(iso);return new Date(d.getTime()-d.getTimezoneOffset()*60000).toISOString().slice(0,19);}
  function bind(form){
   const kind=form.dataset.source||form.dataset.retired,v=state[kind]||{configured:false,revision:0};
   if(!form.querySelector('[data-status]')){form.onsubmit=e=>e.preventDefault();return;}
   const status=form.querySelector('[data-status]'),buttons=[...form.querySelectorAll('button')];
   async function run(work){
    status.textContent='';buttons.forEach(b=>b.disabled=true);
    try{const changed=await work();await load();A.toast(changed===false?t('没有需要保存的改动','Nothing to save'):t('保存成功','Saved'));}
    catch(e){status.textContent=e.message;buttons.forEach(b=>b.disabled=false);}
   }
   const clear=form.querySelector('[data-clear]');
   if(clear)clear.onclick=()=>{if(confirm(t('确认清除这个令牌？之后拉取将改用其他可用令牌或匿名访问。','Clear this token? Later fetches use other available tokens or anonymous access.')))run(()=>API.request(endpoint,{method:'PUT',body:{kind,revision:v.revision,clear:true,expires_at:null}}));};
   if(form.dataset.retired)return;
   const expires=form.elements.expires;
   if(expires){
    expires.value=localExpiry(v.expires_at);
    expires.addEventListener('click',()=>{try{expires.showPicker?.();}catch(_){/* Native keyboard editing remains available. */}});
   }
   form.onsubmit=e=>{e.preventDefault();run(async()=>{
    let changed=false;
    if(form.elements.host){
     const current=section.values||{},values={};
     for(const key of ['name','host','username'])values[key]=form.elements[key].readOnly?'':form.elements[key].value.trim();
     if(['name','host','username'].some(key=>(values[key]||'')!==(current[key]||''))){section=await API.request('/api/admin/settings/code_source',{method:'PATCH',body:{revision:section.revision,values}});changed=true;}
    }
    if(!form.elements.token)return changed;
    const token=form.elements.token.value.trim();
    if(token||expires.value!==localExpiry(v.expires_at)){
     const body={kind,revision:v.revision,clear:false,expires_at:expires.value?new Date(expires.value).toISOString():null};
     if(token)body.token=token;
     await API.request(endpoint,{method:'PUT',body});changed=true;
     // The server reads a new GitHub token's expiry from GitHub in the background.
     if(token&&kind==='github')setTimeout(()=>{if(!box.querySelector('input:focus'))load();},5000);
    }
    return changed;
   });};
  }
  async function load(){
   if(!A.user()||(global&&!A.canManage())){state=null;box.innerHTML='';return;}
   try{
    const [status,list,settings]=await Promise.all([API.request(endpoint),API.request('/v1/code-sources'),global?API.request('/api/admin/settings'):null]);
    state=status;sources=Array.isArray(list)?list:[];settingsAll=settings;section=settings?.sections?.code_source||null;render();
   }catch(e){box.textContent=e.message;}
  }
  A.ready.then(load);
  document.addEventListener('app:auth',load);
  document.addEventListener('langchange',()=>{if(!box.querySelector('input:focus'))render();});
 });
})();
