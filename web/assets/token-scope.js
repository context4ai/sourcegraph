// Token visibility scope: the full-screen popup that picks tags and the public
// switch while previewing the repositories the token reaches, and the Tags
// section of user settings (counts and rename).
(function (root) {
  'use strict';
  const A = root.App, API = root.API, t = A.t, esc = A.esc, $ = s => document.querySelector(s);

  // text describes a scope in one short phrase.
  function text(scope) {
    const tags = scope && scope.tags && scope.tags.length ? t('标签 ' + scope.tags.join('、'), 'tags ' + scope.tags.join(', ')) : t('全部标签', 'all tags');
    return tags + ' · ' + (scope && scope.exclude_public ? t('不含公开', 'no public') : t('含公开', 'with public'));
  }
  const lower = s => String(s).toLowerCase();
  // inScope mirrors the server: tags (any, without case), then the public switch.
  function inScope(r, scope) {
    if (scope.exclude_public && A.isPublic(r)) return false;
    if (!scope.tags.length) return true;
    const want = scope.tags.map(lower);
    return (r.tags || []).some(x => want.includes(lower(x)));
  }

  let tagsCache = null, rowsCache = null;
  const loadTags = () => tagsCache || (tagsCache = API.request('/v1/tags').catch(e => { tagsCache = null; throw e; }));
  const loadRows = () => rowsCache || (rowsCache = API.catalog().catch(e => { rowsCache = null; throw e; }));

  // open shows the popup for a scope and resolves with the chosen scope, or
  // null when closed without saving. save (optional) persists it first.
  function open({ name, scope, save }) {
    const dialog = $('#token-scope-dialog');
    const state = { mode: scope && scope.tags && scope.tags.length ? 'some' : 'all', tags: [...((scope && scope.tags) || [])], exclude_public: !!(scope && scope.exclude_public), tagList: [], rows: null, error: '' };
    $('#token-scope-name').textContent = name || '';
    $('#token-scope-public').checked = !state.exclude_public;
    $('#token-scope-filter').value = '';
    $('#token-scope-filter').placeholder = t('过滤仓库', 'Filter repositories');
    $('#token-scope-error').textContent = '';
    document.querySelectorAll('input[name="token-scope-mode"]').forEach(x => { x.checked = x.value === state.mode; });
    function current() { return { tags: state.mode === 'some' ? state.tags : [], exclude_public: state.exclude_public }; }
    function renderTags() {
      const box = $('#token-scope-tags');
      box.classList.toggle('opacity-40', state.mode !== 'some');
      const known = new Set(state.tagList.map(x => lower(x.tag)));
      const list = [...state.tagList, ...state.tags.filter(x => !known.has(lower(x))).map(x => ({ tag: x, repositories: 0 }))];
      box.innerHTML = list.map(x => {
        const on = state.tags.some(y => lower(y) === lower(x.tag));
        return '<button type="button" data-scope-tag="' + esc(x.tag) + '" aria-pressed="' + on + '" class="rounded-full px-2.5 py-1 text-[13px] ' + (on ? 'bg-ink text-paper' : 'bg-ink/[0.06] text-muted hover:text-ink') + '"' + (state.mode !== 'some' ? ' disabled' : '') + '>' + esc(x.tag) + ' <span class="type-fig opacity-70">' + x.repositories + '</span></button>';
      }).join('') || '<span class="text-[13px] text-muted">' + t('你能看到的仓库还没有标签', 'No tags on the repositories you can see yet') + '</span>';
      box.querySelectorAll('[data-scope-tag]').forEach(b => b.onclick = () => {
        const tag = b.dataset.scopeTag, i = state.tags.findIndex(y => lower(y) === lower(tag));
        if (i >= 0) state.tags.splice(i, 1); else state.tags.push(tag);
        renderTags(); renderRows();
      });
    }
    function renderRows() {
      const list = $('#token-scope-repos');
      if (!state.rows) { list.innerHTML = '<li class="py-6 text-center text-muted">' + t('正在读取仓库…', 'Loading repositories…') + '</li>'; return; }
      const sc = current(), q = lower($('#token-scope-filter').value.trim());
      const shown = state.rows.filter(r => inScope(r, sc));
      const match = shown.filter(r => !q || lower(r.name).includes(q));
      $('#token-scope-count').textContent = t('这个 Token 可访问 ' + shown.length + ' / ' + state.rows.length + ' 个仓库', 'This token reaches ' + shown.length + ' of ' + state.rows.length + ' repositories');
      list.innerHTML = match.slice(0, 500).map(r => '<li class="flex items-center gap-3 py-2"><span class="min-w-0 flex-1 truncate font-mono text-[13px]">' + esc(r.name) + '</span>' + (A.isPublic(r) ? '<span class="text-[12px] text-muted">' + t('公开', 'Public') + '</span>' : '<span class="text-[12px] text-muted">' + t('不公开', 'Not public') + '</span>') + '<span class="flex max-w-[45%] flex-wrap justify-end gap-1">' + (r.tags || []).map(x => '<span class="rounded-full bg-ink/[0.06] px-2 py-0.5 text-[12px] text-muted">' + esc(x) + '</span>').join('') + '</span></li>').join('') || '<li class="py-6 text-center text-muted">' + t('没有符合范围的仓库', 'No repositories in this scope') + '</li>';
      const invalid = state.mode === 'some' && !state.tags.length;
      $('#token-scope-save').disabled = invalid;
      $('#token-scope-error').textContent = invalid ? t('选择至少一个标签，或改为全部标签', 'Pick at least one tag, or choose all tags') : state.error;
    }
    document.querySelectorAll('input[name="token-scope-mode"]').forEach(x => x.onchange = () => { state.mode = x.value; renderTags(); renderRows(); });
    $('#token-scope-public').onchange = () => { state.exclude_public = !$('#token-scope-public').checked; renderRows(); };
    $('#token-scope-filter').oninput = renderRows;
    renderTags(); renderRows();
    loadTags().then(list => { state.tagList = list; renderTags(); }, e => { state.error = e.message || ''; renderRows(); });
    loadRows().then(rows => { state.rows = rows; renderRows(); }, e => { state.error = e.message || ''; state.rows = []; renderRows(); });
    dialog.showModal();
    const overflow = document.documentElement.style.overflow;
    document.documentElement.style.overflow = 'hidden';
    return new Promise(resolve => {
      let done = false;
      const finish = v => { if (done) return; done = true; document.documentElement.style.overflow = overflow; dialog.close(); resolve(v); };
      $('#token-scope-close').onclick = $('#token-scope-cancel').onclick = () => finish(null);
      dialog.oncancel = e => { e.preventDefault(); finish(null); };
      $('#token-scope-save').onclick = async () => {
        const sc = current(), button = $('#token-scope-save');
        if (!save) return finish(sc);
        const restore = A.busyButton(button, t('保存中…', 'Saving…'));
        try { await save(sc); finish(sc); } catch (e) { state.error = (e.message || t('保存失败', 'Save failed')) + (e.code ? ' · ' + e.code : ''); renderRows(); } finally { restore(); }
      };
    });
  }

  // Tags section: counts and rename.
  function mountTags() {
    const state = { rows: [], loaded: false, error: '', target: null };
    function render() {
      $('#tag-error').textContent = state.error;
      $('#tag-rows').innerHTML = state.rows.map((x, i) => '<li class="flex items-center gap-4 px-3 py-3 sm:px-4"><span class="min-w-0 flex-1 truncate font-medium">' + esc(x.tag) + '</span><span class="type-fig text-[13px] text-muted">' + t(x.repositories + ' 个仓库', x.repositories + ' repositories') + (x.manageable ? t('，你管理 ' + x.manageable + ' 个', ', you manage ' + x.manageable) : '') + '</span><button data-rename-tag="' + i + '" class="rounded-control px-2.5 py-1 text-[13px] text-muted hover:bg-ink/[0.05] hover:text-ink disabled:opacity-40"' + (x.manageable && x.manageable === x.repositories ? '' : ' disabled title="' + esc(t('重命名会修改所有带这个标签的仓库，需要你管理全部这些仓库，或请站点管理员操作', 'A rename changes every repository with this tag: you must manage all of them, or ask a site administrator')) + '"') + '>' + t('重命名', 'Rename') + '</button></li>').join('') || '<li class="px-3 py-8 text-center text-[14px] text-muted sm:px-4">' + (state.loaded ? t('还没有标签', 'No tags yet') : t('正在读取…', 'Loading…')) + '</li>';
      $('#tag-rows').querySelectorAll('[data-rename-tag]').forEach(b => b.onclick = () => {
        state.target = state.rows[+b.dataset.renameTag];
        $('#tag-rename-to').value = state.target.tag; $('#tag-rename-error').textContent = '';
        renderDetail(); $('#tag-rename-dialog').showModal(); $('#tag-rename-to').select();
      });
    }
    function renderDetail() {
      const x = state.target; if (!x) return;
      $('#tag-rename-detail').textContent = t('将修改全部 ' + x.repositories + ' 个仓库上的「' + x.tag + '」。标签全站唯一，不能改成已有的标签。', 'Changes "' + x.tag + '" on all ' + x.repositories + ' repositories. Tags are unique across the site, so the new name cannot be an existing tag.');
    }
    async function load() {
      tagsCache = null;
      try { state.rows = await loadTags(); state.error = ''; } catch (e) { state.error = e.message || ''; }
      state.loaded = true; render();
    }
    $('#tag-rename-cancel').onclick = () => $('#tag-rename-dialog').close();
    $('#tag-rename-form').onsubmit = async e => {
      e.preventDefault();
      const to = $('#tag-rename-to').value.trim(), x = state.target;
      if (!x || !to || to === x.tag) { $('#tag-rename-dialog').close(); return; }
      const restore = A.busyButton($('#tag-rename-submit'), t('重命名中…', 'Renaming…'));
      try {
        const out = await API.request('/v1/tags/rename', { method: 'POST', body: { from: x.tag, to } });
        $('#tag-rename-dialog').close();
        A.toast(t('已在 ' + out.renamed.length + ' 个仓库上改为「' + out.to + '」', 'Renamed to "' + out.to + '" on ' + out.renamed.length + ' repositories') + (out.tokens_updated ? t('，' + out.tokens_updated + ' 个 Token 范围已更新', '; ' + out.tokens_updated + ' token scopes updated') : ''));
        rowsCache = null; await load();
        document.dispatchEvent(new CustomEvent('tags:changed'));
      } catch (err) { $('#tag-rename-error').textContent = (err.message || '') + (err.code ? ' · ' + err.code : ''); }
      finally { restore(); }
    };
    document.addEventListener('langchange', () => { render(); renderDetail(); });
    return { load };
  }

  root.TokenScope = { open, text, mountTags };
})(window);
