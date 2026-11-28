// Query error list shared by the error log page (administrators: every
// repository, with a repository filter) and the repository page (its managers:
// that repository). Newest first, cursor pages of 20/50/100 (the size is kept
// in localStorage); each item is three lines — code and operation, reason,
// then repository, caller, duration and batch result.
(function () {
  'use strict';
  var SIZES = [20, 50, 100], SIZE_KEY = 'sg-query-errors-size';
  function mount(root, opts) {
    var A = window.App, API = window.API, t = A.t, esc = A.esc;
    var size = 20;
    try { var saved = +localStorage.getItem(SIZE_KEY); if (SIZES.indexOf(saved) >= 0) size = saved; } catch (_) {}
    var st = { rows: [], next: '', cursor: '', back: [], total: 0, busy: false, error: '', repo: opts.repo || '', seq: 0, ctl: null };
    function ago(x) {
      var s = Math.max(0, Math.round((Date.now() - Date.parse(x)) / 1000));
      return s < 60 ? t(s + ' 秒前', s + 's ago') : s < 3600 ? t(Math.round(s / 60) + ' 分钟前', Math.round(s / 60) + 'm ago') : s < 86400 ? t(Math.round(s / 3600) + ' 小时前', Math.round(s / 3600) + 'h ago') : new Date(x).toLocaleString(A.lang() === 'en' ? 'en-US' : 'zh-CN');
    }
    // Batch outcome, or that a retry was not tracked (records are not linked to later requests).
    function batch(e) {
      var b = window.QueryErrorModel && window.QueryErrorModel.batch(e);
      if (!b) return t('重试状态未知', 'retry status unknown');
      var state = b.succeeded > 0 ? t('部分成功', 'Partial success') : b.hasContent ? t('部分内容已返回', 'Partial content returned') : t('批量请求未完成', 'Batch did not complete');
      return state + t(' · 成功 ' + b.succeeded + '/' + b.total + ' 项，失败 ' + b.failed + ' 项', ' · ' + b.succeeded + '/' + b.total + ' items succeeded, ' + b.failed + ' failed') + (b.unfinished ? t('，未完成 ' + b.unfinished + ' 项', ', ' + b.unfinished + ' unfinished') : '');
    }
    function item(e, i) {
      var actor = String(e.actor || '').replace(/([0-9a-f]{12})[0-9a-f]{20,}/, '$1…');
      var meta = [opts.repo ? '' : (e.repository || t('无仓库', 'no repository')), actor, (e.duration_ms || 0) + ' ms', batch(e)].filter(Boolean).map(esc).join('<span class="px-1.5 text-muted/50">·</span>');
      return '<li><button type="button" data-open="' + i + '" class="row-hover block w-full rounded-control px-3 py-3 text-left">' +
        '<span class="flex flex-wrap items-baseline gap-x-3 gap-y-0.5"><span class="font-mono text-[13px] ' + (e.level === 'warning' ? 'text-warn' : 'text-danger') + '">' + esc(e.code || 'ERROR') + '</span>' + (e.level === 'warning' ? '<span class="type-fig text-warn">' + t('警告', 'Warning') + '</span>' : '') + '<span class="font-mono text-[12.5px] text-muted">' + esc(e.operation || '') + (e.transport ? ' · ' + esc(e.transport) : '') + '</span><span class="ml-auto whitespace-nowrap text-[12px] text-muted" title="' + esc(new Date(e.time).toLocaleString()) + '">' + esc(ago(e.time)) + '</span></span>' +
        '<span class="mt-1 line-clamp-2 block break-words text-[14px]">' + esc(e.message || '') + '</span>' +
        '<span class="mt-1 block truncate text-[12px] text-muted">' + meta + '</span></button></li>';
    }
    function render() {
      var pages = Math.max(1, Math.ceil(st.total / size)), page = st.back.length + 1;
      var pager = (st.total > size ? '<button type="button" data-prev class="rounded-control px-2 py-1 hover:bg-sand hover:text-ink disabled:pointer-events-none disabled:opacity-35"' + (st.busy || !st.back.length ? ' disabled' : '') + ' aria-label="' + t('上一页', 'Previous page') + '">‹</button><span class="min-w-[44px] text-center font-mono">' + page + ' / ' + pages + '</span><button type="button" data-next class="rounded-control px-2 py-1 hover:bg-sand hover:text-ink disabled:pointer-events-none disabled:opacity-35"' + (st.busy || !st.next ? ' disabled' : '') + ' aria-label="' + t('下一页', 'Next page') + '">›</button>' : '') +
        '<label class="ml-1 inline-flex items-center gap-1.5"><span>' + t('每页', 'Per page') + '</span><select data-size class="rounded-control bg-ink/[0.04] px-2 py-1 text-[12.5px] text-ink outline-none">' + SIZES.map(function (n) { return '<option value="' + n + '"' + (n === size ? ' selected' : '') + '>' + n + '</option>'; }).join('') + '</select></label>' +
        '<button type="button" data-refresh class="ml-1 rounded-control px-2 py-1 hover:bg-sand hover:text-ink"' + (st.busy ? ' disabled' : '') + '>' + t('刷新', 'Refresh') + '</button>';
      var filter = opts.repo ? '' : '<input data-repo value="' + esc(st.repo) + '" placeholder="' + t('按仓库筛选（完整名称）', 'Filter by repository (full name)') + '" class="w-64 rounded-control bg-ink/[0.04] px-3 py-1.5 font-mono text-[13px] outline-none placeholder:text-muted/70 focus:bg-ink/[0.06]">';
      root.innerHTML = '<div class="flex flex-wrap items-center gap-3">' + filter + '<span class="type-fig">' + (st.busy && !st.rows.length ? t('读取中…', 'Loading…') : t('共 ' + st.total + ' 条', st.total + ' records')) + '</span><span class="ml-auto flex items-center gap-1 text-[12.5px] text-muted">' + pager + '</span></div>' +
        (st.error ? '<p role="alert" class="mt-4 text-[14px] text-danger">' + esc(st.error) + '</p>' : '') +
        '<ul class="mt-3 divide-y rule">' + (st.rows.length ? st.rows.map(item).join('') : '<li class="px-3 py-8 text-[14px] text-muted">' + (st.busy ? t('正在读取…', 'Loading…') : t('暂无已记录的查询失败', 'No recorded query failures')) + '</li>') + '</ul>';
      var q = function (s) { return root.querySelector(s); };
      if (q('[data-prev]')) q('[data-prev]').onclick = function () { load(st.back[st.back.length - 1], st.back.slice(0, -1)); };
      if (q('[data-next]')) q('[data-next]').onclick = function () { load(st.next, st.back.concat([st.cursor])); };
      q('[data-size]').onchange = function (e) { size = +e.target.value; try { localStorage.setItem(SIZE_KEY, String(size)); } catch (_) {} load(); };
      q('[data-refresh]').onclick = function () { load(st.cursor, st.back); };
      if (q('[data-repo]')) q('[data-repo]').onchange = function (e) { st.repo = e.target.value.trim(); load(); };
      root.querySelectorAll('[data-open]').forEach(function (b) { b.onclick = function () { if (opts.onOpen) opts.onOpen(st.rows[+b.dataset.open]); }; });
    }
    async function load(after, back) {
      after = after || ''; back = back || [];
      if (st.ctl) st.ctl.abort();
      st.ctl = new AbortController(); var seq = ++st.seq; st.busy = true; st.error = ''; render();
      var params = new URLSearchParams({ limit: String(size) });
      if (st.repo) params.set('repo', st.repo);
      if (after) params.set('after', after);
      try {
        var out = await API.request(opts.endpoint + '?' + params, { signal: st.ctl.signal });
        if (seq !== st.seq) return;
        st.rows = out.items || []; st.next = out.next_cursor || ''; st.total = out.total || st.rows.length; st.cursor = after; st.back = back;
        if (opts.onPage) opts.onPage(out);
      } catch (e) {
        if (seq !== st.seq || e.name === 'AbortError') return;
        st.error = (e.message || t('读取失败', 'Failed to load')) + (e.code ? ' · ' + e.code : '');
        if (e.code === 'ERROR_LOG_LIST_CHANGED') { st.rows = []; st.back = []; st.cursor = ''; st.next = ''; }
      } finally { if (seq === st.seq) { st.busy = false; render(); } }
    }
    document.addEventListener('langchange', render);
    load();
    return { reload: function () { load(); }, abort: function () { st.seq++; if (st.ctl) st.ctl.abort(); } };
  }
  window.QueryErrorList = { mount: mount };
})();
