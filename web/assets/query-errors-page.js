(function () {
  'use strict';
  // Site administrators: every repository (QueryErrorList, with a repository
  // filter); an item opens the detail drawer.
  const A=window.App,API=window.API,t=A.t,esc=A.esc,$=s=>document.querySelector(s),endpoint='/api/admin/settings/query-errors';
  let list=null,detailSequence=0,detailController,detail=null,clearing=false;
  function message(e){return (e.message||t('读取失败','Failed to load'))+(e.code?' · '+e.code:'');}
  function gate(){
    const allowed=!!A.user()&&A.canManage();
    $('#logs-content').classList.toggle('hidden',!allowed);
    $('#access-state').textContent=allowed?'':t('请使用站点管理员账号登录后查看错误日志；仓库管理员可在仓库页查看自己仓库的错误。','Sign in as a site administrator to view error logs; repository managers see their repositories\' errors on the repository page.');
    if(!allowed){list?.abort();detailSequence++;detailController?.abort();detail=null;$('#detail-body').replaceChildren();$('#error-drawer').close();$('#clear-logs-dialog').close();}
    return allowed;
  }
  function batchText(e){
    const b=window.QueryErrorModel.batch(e);
    if(!b)return '';
    const state=b.succeeded>0?t('部分成功','Partial success'):b.hasContent?t('部分内容已返回','Partial content returned'):t('批量请求未完成','Batch did not complete');
    return state+t(' · 成功 '+b.succeeded+'/'+b.total+' 项，失败 '+b.failed+' 项',' · '+b.succeeded+'/'+b.total+' items succeeded, '+b.failed+' failed')+(b.unfinished?t('，未完成 '+b.unfinished+' 项',', '+b.unfinished+' unfinished'):'');
  }
  // Where a slow, canceled or timed-out query spent its time (stage names are
  // the service's steps); the step it ended in is marked.
  function stagesHTML(detail){
    const stages=window.QueryErrorModel.stages(detail);
    if(!stages.length)return '';
    const total=Number.isSafeInteger(detail.total_ms)?'<p class="mt-1 text-[13px] text-muted">'+t('含鉴权共 ','Total including authentication: ')+esc(String(detail.total_ms))+' ms</p>':'';
    return '<h3 class="mt-8 font-medium">'+t('耗时分布','Time by step')+'</h3>'+total+'<dl class="mt-3 space-y-1 font-mono text-[13px]">'+stages.map(s=>'<div class="flex gap-4"><dt class="min-w-[9rem] text-muted">'+esc(s.name)+(s.count>1?' ×'+esc(String(s.count)):'')+'</dt><dd>'+esc(String(s.ms))+' ms'+(s.final?t(' · 结束于此步',' · ended here'):'')+'</dd></div>').join('')+'</dl>';
  }
  function renderDetail(){
    if(!detail)return;
    const labels={time:t('时间','Time'),operation:t('操作','Operation'),transport:t('协议','Transport'),repository:t('仓库','Repository'),request_id:'Request ID',id:t('日志 ID','Log ID'),instance:t('实例','Instance'),actor:t('调用身份','Actor'),duration_ms:t('耗时（ms）','Duration (ms)'),code:t('错误码','Error code'),message:t('原因','Reason')};
    $('#detail-body').innerHTML='<p class="mb-6 text-[13px] text-muted">'+t('这是一次历史失败，不代表仓库当前不可查询。未关联后续请求，无法判断是否已重试成功。','This is a historical failure, not the current repository health. Later requests are not linked, so retry success is unknown.')+'</p>'+(batchText(detail)?'<p class="mb-6 text-[14px]">'+esc(batchText(detail))+'</p>':'')+'<dl class="space-y-5">'+Object.entries(labels).map(([key,label])=>'<div><dt class="text-[13px] text-muted">'+esc(label)+'</dt><dd class="mt-1 break-all font-mono text-[13px]'+(key==='code'?(detail.level==='warning'?' text-warn':' text-danger'):'')+'">'+esc(String(detail[key]??'—'))+(key==='code'&&detail.level==='warning'?t(' · 警告（由请求本身导致，不计入错误率）',' · warning (caused by the request itself; not counted in the error rate)'):'')+'</dd></div>').join('')+'</dl>'+stagesHTML(detail)+'<h3 class="mt-8 font-medium">'+t('请求上下文','Request context')+'</h3><pre id="detail-context" class="mt-3 whitespace-pre-wrap break-all rounded-doc bg-sand p-4 text-[12px]"></pre>'+(detail.context_truncated?'<p class="mt-2 text-muted">'+t('上下文过长，已截断。','Context exceeded the limit and was truncated.')+'</p>':'');
    if(detail.query_fragment || detail.suggested_query || detail.suggestion_omitted){
      const recovery=document.createElement('section');
      recovery.className='mt-6 rounded-doc bg-sand p-4';
      recovery.innerHTML='<h3 class="font-medium">'+t('修正建议','Recovery guidance')+'</h3>';
      if(detail.query_fragment) recovery.innerHTML+='<p class="mt-3 text-[13px] text-muted">'+t('错误片段（可能截短）','Query fragment (may be shortened)')+'</p><pre class="mt-2 whitespace-pre-wrap break-all text-[12px]">'+esc(detail.query_fragment)+'</pre>';
      if(detail.suggested_query){
        recovery.innerHTML+='<div class="mt-4 flex items-center justify-between gap-3"><p class="text-[13px] text-muted">'+t('完整建议查询','Suggested full query')+'</p><button id="copy-suggested-query" class="text-[13px] hover:underline underline-offset-4">'+t('复制查询','Copy query')+'</button></div><pre class="mt-2 whitespace-pre-wrap break-all text-[12px]">'+esc(detail.suggested_query)+'</pre><p class="mt-3 text-[13px] text-muted">'+t('确认符合原意后，仅替换 q，保留原仓库、版本和目录范围，重试一次。服务未自动执行此建议。','If this matches your intent, replace only q and retry once with the same repository, revision and paths. The service did not execute this suggestion.')+'</p>';
      } else if(detail.suggestion_omitted) recovery.innerHTML+='<p class="mt-3 text-[13px] text-muted">'+t('建议查询过长或含敏感内容，未保存可执行副本。请检查原调用返回。','The suggestion was too long or contained sensitive data. No executable copy was saved; check the original tool response.')+'</p>';
      $('#detail-body').prepend(recovery);
      if(detail.suggested_query) $('#copy-suggested-query').onclick=()=>A.copy(detail.suggested_query);
    } else if(detail.code==='INVALID_QUERY'){
      const note=document.createElement('p');note.className='mt-5 text-[13px] text-muted';note.textContent=t('此记录没有保存建议查询，可能来自旧版本或该语法没有确定的修正建议。','No suggested query was saved; this may be an older record or syntax without a definite correction.');$('#detail-body').append(note);
    }
    let context=detail.context||'';try{context=JSON.stringify(JSON.parse(context),null,2);}catch(_){}$('#detail-context').textContent=context;
  }
  async function openDetail(id){
    if(clearing||!gate())return;detailController?.abort();detailController=new AbortController();const seq=++detailSequence;detail=null;$('#detail-body').textContent=t('正在读取…','Loading…');if(!$('#error-drawer').open)$('#error-drawer').showModal();$('#close-detail').focus();
    try{const out=await API.request(endpoint+'?id='+encodeURIComponent(id),{signal:detailController.signal});if(seq!==detailSequence)return;detail=out;renderDetail();}
    catch(e){if(seq===detailSequence&&e.name!=='AbortError'){$('#detail-body').textContent=message(e);if(e.status===401||e.status===403){await API.loadSession();gate();}}}
  }
  function start(){
    if(!gate()||list)return;
    list=QueryErrorList.mount($('#error-list'),{endpoint,onOpen:e=>openDetail(e.id),onPage:out=>{const d=out.dropped_current_instance||0;$('#summary').textContent=d?t('应答实例丢弃 '+d+' 条日志','Dropped on the answering instance: '+d):'';}});
  }
  $('#close-detail').onclick=()=>$('#error-drawer').close();
  $('#error-drawer').addEventListener('close',()=>{detailSequence++;detailController?.abort();detail=null;$('#detail-body').replaceChildren();});
  $('#error-drawer').addEventListener('click',e=>{const r=e.currentTarget.getBoundingClientRect();if(e.clientX<r.left||e.clientX>r.right) e.currentTarget.close();});
  const clearDialog=$('#clear-logs-dialog');
  $('#clear-logs').onclick=()=>{if(clearing||!gate())return;$('#clear-logs-error').textContent='';clearDialog.showModal();$('#clear-logs-cancel').focus();};
  $('#clear-logs-cancel').onclick=()=>{if(!clearing)clearDialog.close();};
  clearDialog.addEventListener('cancel',e=>{if(clearing)e.preventDefault();});
  $('#clear-logs-confirm').onclick=async()=>{
    if(clearing||!gate())return;clearing=true;$('#clear-logs-confirm').disabled=true;$('#clear-logs-cancel').disabled=true;
    try{
      await API.request(endpoint,{method:'DELETE'});
      detailSequence++;detailController?.abort();detail=null;$('#detail-body').replaceChildren();$('#error-drawer').close();
      clearDialog.close();A.toast(t('日志已清除','Logs cleared'));list?.reload();
    }catch(e){$('#clear-logs-error').textContent=message(e);if(e.status===401||e.status===403){await API.loadSession();gate();}}
    finally{clearing=false;$('#clear-logs-confirm').disabled=false;$('#clear-logs-cancel').disabled=false;}
  };
  document.addEventListener('app:auth',start);document.addEventListener('langchange',()=>{gate();renderDetail();});
  window.addEventListener('pagehide',()=>{list?.abort();detailSequence++;detailController?.abort();});
  API.ready.then(start);
})();
