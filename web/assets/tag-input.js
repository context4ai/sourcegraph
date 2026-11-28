(function (root) {
  'use strict';

  // Repository tags: chips with ×, Enter or comma adds the typed tag, Backspace
  // on an empty field removes the last one. Suggestions come from suggest(),
  // which may return a promise (tags of the repositories the person manages).
  // Same rules as the server: up to 20 tags, 1-32 letters, digits, '.', '_' or '-'.
  const MAX_TAGS = 20, MAX_LENGTH = 32, PATTERN = /^[\p{L}\p{N}._-]+$/u;

  function check(tag) {
    const t = root.App.t;
    if ([...tag].length > MAX_LENGTH || !PATTERN.test(tag)) throw new Error(t('标签为 1-32 个字母、数字、.、_ 或 -，不能含空格或逗号：', 'Tags are 1-32 letters, digits, ., _ or - (no spaces or commas): ') + tag);
  }

  function mount(input, {tags = [], suggest = () => [], onChange = () => {}} = {}) {
    const A = root.App, doc = input.ownerDocument;
    let names = tags.slice(), error = '', pool = null, composing = false;
    const control = doc.createElement('div');
    control.className = 'tag-input mt-2';
    const box = doc.createElement('div');
    box.className = 'flex min-h-[38px] flex-wrap items-center gap-1.5 rounded-control bg-ink/[0.04] px-2 py-1.5 ring-1 ring-transparent focus-within:ring-ink/20';
    const list = doc.createElement('datalist');
    list.id = input.id + '-suggestions';
    const message = doc.createElement('p');
    message.className = 'mt-1.5 text-[13px] text-danger empty:hidden';
    message.setAttribute('role', 'alert');
    input.replaceWith(control);
    input.autocomplete = 'off';
    input.spellcheck = false;
    input.setAttribute('list', list.id);
    input.className = 'min-w-[8rem] flex-1 bg-transparent px-1 py-0.5 text-[13.5px] outline-none';
    control.append(box, list, message);

    function showError(value) { error = value; message.textContent = value; input.setAttribute('aria-invalid', value ? 'true' : 'false'); }
    function changed() { showError(''); onChange(names.slice()); }
    function has(tag) { return names.some(n => n.toLowerCase() === tag.toLowerCase()); }
    function renderSuggestions() {
      list.replaceChildren(...(pool || []).filter(tag => !has(tag)).map(tag => { const o = doc.createElement('option'); o.value = tag; return o; }));
    }
    function render() {
      box.replaceChildren();
      names.forEach(name => {
        const chip = doc.createElement('span');
        chip.dataset.tag = name;
        chip.className = 'inline-flex items-center gap-1 rounded-full bg-ink/[0.07] py-0.5 pl-2.5 pr-1 text-[12.5px]';
        const label = doc.createElement('span');
        label.textContent = name;
        const remove = doc.createElement('button');
        remove.type = 'button';
        remove.className = 'rounded-full px-1 text-muted hover:bg-ink/[0.08] hover:text-ink';
        remove.setAttribute('aria-label', A.t('移除标签 ', 'Remove tag ') + name);
        remove.textContent = '×';
        remove.onclick = () => { names = names.filter(n => n !== name); changed(); render(); input.focus(); };
        chip.append(label, remove);
        box.append(chip);
      });
      box.append(input);
      input.placeholder = names.length ? '' : A.t('输入标签后回车', 'Type a tag, press Enter');
      renderSuggestions();
      showError(error);
    }
    function commit() {
      const typed = input.value.split(/[,，]/).map(s => s.trim()).filter(Boolean);
      const next = names.slice();
      for (const tag of typed) { check(tag); if (!next.some(n => n.toLowerCase() === tag.toLowerCase())) next.push(tag); }
      if (next.length > MAX_TAGS) throw new Error(A.t('最多 ' + MAX_TAGS + ' 个标签', 'At most ' + MAX_TAGS + ' tags'));
      const didChange = next.length !== names.length;
      names = next;
      input.value = '';
      if (didChange) changed(); else showError('');
      render();
      return names.slice();
    }
    function addPending() { try { commit(); } catch (e) { showError(e.message); } }
    async function loadSuggestions() {
      if (pool) return;
      try { pool = [...new Set(((await suggest()) || []).filter(Boolean))].sort((a, b) => a.localeCompare(b)); } catch (_) { pool = []; }
      renderSuggestions();
    }
    input.addEventListener('focus', loadSuggestions);
    input.addEventListener('compositionstart', () => { composing = true; });
    input.addEventListener('compositionend', () => { composing = false; });
    input.addEventListener('keydown', e => {
      if (e.key === 'Backspace' && !input.value && names.length) { names = names.slice(0, -1); changed(); render(); return; }
      if (e.key !== 'Enter' && e.key !== ',') return;
      e.stopPropagation();
      if (composing || e.isComposing || e.keyCode === 229) return;
      e.preventDefault();
      addPending();
    });
    // Picking a suggestion fills the field; add it at once.
    input.addEventListener('input', e => { if (e.inputType === 'insertReplacementText') addPending(); });
    input.addEventListener('blur', () => { if (input.value.trim()) addPending(); });
    render();
    return { value: () => commit(), snapshot: () => names.slice(), refresh: render };
  }

  root.TagInput = { mount, MAX_TAGS, MAX_LENGTH };
})(typeof window === 'undefined' ? globalThis : window);
