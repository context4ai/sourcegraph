(function(root){
 'use strict';
 function batch(e){
  const b=e.batch;
  if(e.operation!=='read_many'||!b)return null;
  if(![b.total,b.succeeded,b.failed,b.content_items].every(Number.isSafeInteger)||b.total<1||b.total>10||b.succeeded<0||b.failed<0||b.content_items<0||b.content_items>b.total||b.succeeded+b.failed>b.total||b.content_items<b.succeeded)return null;
  return {total:b.total,succeeded:b.succeeded,failed:b.failed,unfinished:b.total-b.succeeded-b.failed,hasContent:b.content_items>0};
 }
 // Steps of a slow, canceled or timed-out query (see the query log); invalid
 // entries are dropped rather than shown.
 function stages(e){
  if(!Array.isArray(e.stages))return [];
  return e.stages.filter(s=>s&&typeof s.name==='string'&&Number.isSafeInteger(s.ms)&&s.ms>=0&&Number.isSafeInteger(s.count)&&s.count>=0).slice(0,16).map(s=>({name:s.name,ms:s.ms,count:s.count,final:s.final===true}));
 }
 const api={batch,stages};
 if(typeof module==='object'&&module.exports)module.exports=api;
 else root.QueryErrorModel=api;
})(typeof window==='object'?window:globalThis);
