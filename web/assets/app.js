// Shared application chrome; browser identity is loaded from the server session.
(function () {
  // Deployment profile (config/deployment.json): sites, links and names shown
  // by this website, so a private deployment shows its own.
  var DEP = window.DEPLOYMENT || {};
  var DOCS = DEP.docs || {};
  var NAV = [
    { key: 'search', href: '/sourcegraph/', zh: '搜索', en: 'Search' },
    { key: 'connect', href: '/sourcegraph/connect', zh: '接入', en: 'Connect' },
    { key: 'repos', href: '/sourcegraph/repos', zh: '仓库', en: 'Repositories' },
    { key: 'ops', href: '/sourcegraph/operations', zh: '状态', en: 'Status' },
    DOCS.home ? { key: 'docs', href: DOCS.home, zh: '文档', en: 'Docs', external: true } : null,
  ].filter(Boolean);

  var svg = function (d, cls, width) { return '<svg viewBox="0 0 24 24" class="' + (cls || 'h-4 w-4') + '" fill="none" stroke="currentColor" stroke-width="' + (width || 1.7) + '" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + d + '</svg>'; };
  // Where this site's own source lives; configured by deployment defaults so forks can point elsewhere.
  var SOURCE_REPO = /^https:\/\//.test((window.DEPLOYMENT && window.DEPLOYMENT.source_repository) || '') ? (window.DEPLOYMENT && window.DEPLOYMENT.source_repository) || '' : '';
  var ICON = {
    // Header tools share the context4ai.org line icons: Lucide "sun", "moon", "github" and "code" (ISC License, lucide.dev).
    sun: svg('<circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/>', 'h-4 w-4', 1.5),
    moon: svg('<path d="M20 14.5A8 8 0 0 1 9.5 4 8 8 0 1 0 20 14.5Z"/>', 'h-4 w-4', 1.5),
    source: /^https:\/\/github\.com\//.test(SOURCE_REPO)
      ? svg('<path d="M15 22v-4a4.8 4.8 0 0 0-1-3.5c3 0 6-2 6-5.5.08-1.25-.27-2.48-1-3.5.28-1.15.28-2.35 0-3.5 0 0-1 0-3 1.5-2.64-.5-5.36-.5-8 0C6 2 5 2 5 2c-.3 1.15-.3 2.35 0 3.5A5.4 5.4 0 0 0 4 9c0 3.5 3 5.5 6 5.5-.39.49-.68 1.05-.85 1.65-.17.6-.22 1.23-.15 1.85v4"/><path d="M9 18c-4.51 2-5-2-7-2"/>', 'h-4 w-4', 1.5)
      : svg('<path d="m16 18 6-6-6-6"/><path d="m8 6-6 6 6 6"/>', 'h-4 w-4', 1.5),
    lock: svg('<rect x="5" y="11" width="14" height="9" rx="2"/><path d="M8 11V8a4 4 0 0 1 8 0v3"/>', 'h-3.5 w-3.5'),
    copy: svg('<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15V5a1 1 0 0 1 1-1h10"/>', 'h-3.5 w-3.5'),
    arrow: svg('<path d="M7 17 17 7M8 7h9v9"/>', 'h-3.5 w-3.5'),
    chevron: svg('<path d="m7 10 5 5 5-5"/>', 'h-3.5 w-3.5'),
    x: svg('<path d="M18 6 6 18M6 6l12 12"/>', 'h-3.5 w-3.5'),
    enter: svg('<path d="M9 10 4 15l5 5"/><path d="M20 4v7a4 4 0 0 1-4 4H4"/>', 'h-3.5 w-3.5'),
  };

  // Brand mark: a 5x5 dot matrix, the same vocabulary as the search field.
  var MARK = (function () {
    var on = '0111010001100011000101110'.split('');
    var dots = '';
    for (var i = 0; i < 25; i++) {
      var x = 2.4 + (i % 5) * 4.8, y = 2.4 + Math.floor(i / 5) * 4.8;
      dots += '<circle cx="' + x + '" cy="' + y + '" r="1.35" opacity="' + (on[i] === '1' ? 1 : 0.22) + '"/>';
    }
    return '<svg viewBox="0 0 24 24" class="h-5 w-5" fill="currentColor">' + dots + '<circle cx="21.6" cy="21.6" r="1.35" fill="oklch(var(--live))"/></svg>';
  })();
  // The header brand: mark and site name.
  // A public site (see publicsite.Site) names its own home and brand on <html>.
  var SITE_HOME = document.documentElement.dataset.siteHome || '/';
  // Site name: website settings, else the deployment's, else "Sourcegraph".
  // The last name read is cached so the header does not flash the default.
  var BRAND_DEFAULT = document.documentElement.dataset.brand || 'Sourcegraph';
  var BRAND = (function () { try { return localStorage.getItem('sg-site-name') || BRAND_DEFAULT; } catch (_) { return BRAND_DEFAULT; } })();
  function loadSiteName() {
    fetch(MOUNT + '/site-settings', { credentials: 'same-origin', cache: 'no-store' }).then(function (r) { return r.ok ? r.json() : null; }).then(function (v) {
      if (!v) return;
      var name = (v.appearance && v.appearance.site_name) || BRAND_DEFAULT;
      try { if (name === BRAND_DEFAULT) localStorage.removeItem('sg-site-name'); else localStorage.setItem('sg-site-name', name); } catch (_) {}
      if (name !== BRAND) { BRAND = name; renderHeader(); }
    }).catch(function () {});
  }
  var BRAND_MARK = MARK.replace('class="h-5 w-5"', 'class="h-[22px] w-[22px]"');

  // Preferences use the keys and values of the homepage and documentation site on this origin.
  function lang() { try { var l = localStorage.getItem('context-locale'); return (l ? /^zh/i.test(l) : navigator.language.startsWith('zh')) ? 'zh' : 'en'; } catch (_) { return 'zh'; } }
  function toggleLang() { try { localStorage.setItem('context-locale', lang() === 'en' ? 'zh-CN' : 'en-US'); } catch (_) {} }
  function t(zh, en) { return lang() === 'en' ? en : zh; }
  function user() { return window.API.session && window.API.session.user || null; }
  function canManage() { return !!(window.API.session && window.API.session.permissions.manage); }
  function esc(s) { return String(s).replace(/[&<>"']/g, function (c) { return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]; }); }
  function isDark() { return document.documentElement.classList.contains('dark'); }

  function applyLang() {
    var en = lang() === 'en';
    document.documentElement.lang = en ? 'en' : 'zh-CN';
    document.querySelectorAll('[data-en]').forEach(function (el) {
      if (el.dataset.zh === undefined) el.dataset.zh = el.innerHTML;
      el.innerHTML = en ? el.dataset.en : el.dataset.zh;
    });
    document.querySelectorAll('[data-en-ph]').forEach(function (el) {
      if (el.dataset.zhPh === undefined) el.dataset.zhPh = el.getAttribute('placeholder') || '';
      el.setAttribute('placeholder', en ? el.dataset.enPh : el.dataset.zhPh);
    });
  }

  // Fills deployment values into the page before languages are applied:
  // data-dep-text and data-dep-href name a value (dotted path, or cli_install);
  // an empty link removes its data-dep-optional container (or itself);
  // data-dep-show removes the element when the value is empty or false. The
  // site list and the connect lede are rendered from the sites and links.
  function depValue(path) {
    if (path === 'source_repository_name') { try { return new URL(DEP.source_repository).pathname.replace(/^\/|\/$/g, ''); } catch (_) { return ''; } }
    if (path === 'cli_install') { var c = DEP.cli || {}; return c.package ? 'npm i -g ' + c.package + (c.registry ? ' --registry ' + c.registry : '') : ''; }
    return path.split('.').reduce(function (v, k) { return v && v[k] !== undefined ? v[k] : ''; }, DEP);
  }
  function both(el, zh, en) { el.innerHTML = zh; if (zh !== en) el.dataset.en = en; }
  function fillDeployment() {
    document.querySelectorAll('[data-dep-text]').forEach(function (el) { var v = depValue(el.dataset.depText); if (v) el.textContent = v; });
    document.querySelectorAll('[data-dep-href]').forEach(function (el) {
      var v = depValue(el.dataset.depHref);
      if (v) el.setAttribute('href', v); else (el.closest('[data-dep-optional]') || el).remove();
    });
    document.querySelectorAll('[data-dep-show]').forEach(function (el) { if (!depValue(el.dataset.depShow)) el.remove(); });
    var intro = document.getElementById('sites-intro'), si = DEP.sites_intro;
    if (intro && si) both(intro, esc(si.zh || ''), esc(si.en || si.zh || ''));
    var about = document.getElementById('connect-about'), ab = DEP.about;
    if (about) { if (ab && (ab.zh || ab.en)) both(about, esc(ab.zh || ab.en), esc(ab.en || ab.zh)); else about.remove(); }
    var list = document.getElementById('site-list');
    // With one site there is no address to choose.
    if (list && (DEP.sites || []).length < 2) { var section = document.getElementById('sites'); if (section) section.remove(); list = null; }
    if (list) list.innerHTML = (DEP.sites || []).map(function (s) {
      var u = new URL(s.url), sum = s.summary || {};
      return '<div class="flex items-baseline gap-4"><span class="w-16 shrink-0 font-mono text-[12px] text-muted">' + esc(s.label) + '</span><div class="min-w-0"><p class="break-all font-mono text-[14px]">' + esc(u.host + u.pathname.replace(/\/$/, '')) + '</p>' +
        (sum.zh || sum.en ? '<p class="mt-0.5 text-[13px] text-muted"' + (sum.en && sum.en !== sum.zh ? ' data-en="' + esc(esc(sum.en)) + '"' : '') + '>' + esc(sum.zh || sum.en) + '</p>' : '') + '</div></div>';
    }).join('');
    var lede = document.getElementById('connect-lede');
    if (lede) {
      var a = function (href, label) { return '<a href="' + esc(href) + '" target="_blank" rel="noopener noreferrer" class="underline underline-offset-2 hover:text-ink">' + label + '</a>'; };
      var links = [[SKILLS_URL(), 'Skills', 'Skills'], [DOCS.http_mcp, 'HTTP、MCP', 'HTTP, MCP'], [DOCS.cli, 'CLI', 'CLI']].filter(function (l) { return l[0]; });
      var zh = links.map(function (l) { return a(l[0], l[1]); }).join('、'), en = links.map(function (l) { return a(l[0], l[2]); });
      en = en.length > 1 ? en.slice(0, -1).join(', ') + ' and ' + en[en.length - 1] : en.join('');
      both(lede, '按使用场景选择对应的接入配置' + (zh ? '，可选 ' + zh : ''), 'Choose the setup for your scenario' + (en ? '; options include ' + en : ''));
    }
  }
  function SKILLS_URL() { return (DEP.skill || {}).market_url || ''; }

  function toggleTheme() {
    var next = isDark() ? 'light' : 'dark';
    try { localStorage.setItem('context-theme', next); } catch (_) {}
    var apply = function () { document.documentElement.classList.toggle('dark', next === 'dark'); renderHeader(); };
    if (document.startViewTransition && !matchMedia('(prefers-reduced-motion: reduce)').matches) document.startViewTransition(apply);
    else apply();
    document.dispatchEvent(new Event('themechange'));
  }

  function initial(u) {
    var m = /[A-Za-z]/.exec(u.name || '') || /[A-Za-z0-9]/.exec(u.email || '');
    return (m ? m[0] : (u.name || '?').slice(0, 1)).toUpperCase();
  }

  function avatar(u) {
    var letter = '<span class="grid h-7 w-7 place-items-center rounded-full bg-ink text-[12px] font-medium text-paper">' + esc(initial(u)) + '</span>';
    if (!u.picture || !/^https:\/\//.test(u.picture)) return letter;
    return '<img src="' + esc(u.picture) + '" alt="" class="h-7 w-7 rounded-full object-cover" onerror="this.outerHTML=this.dataset.fallback" data-fallback="' + esc(letter) + '">';
  }

  // The sites of this deployment (config/deployment.json "sites"): each has an
  // address (host and base path), a label and a note saying which service
  // answers and from which network. A switch keeps the page: the path after
  // each site's base is the same.
  var SITES = (DEP.sites || []).map(function (s) {
    var u = new URL(s.url);
    var aliases = (s.aliases || []).map(function (a) { var v = new URL(a); return { host: v.host, base: v.pathname.replace(/\/$/, '') }; });
    return { id: s.id, label: s.label, host: u.host, base: u.pathname.replace(/\/$/, ''), note: s.note || '', notice: s.notice, production: s.production_entry, aliases: aliases, suffix: s.domain_suffix || '' };
  });
  // The server rewrites this quoted route prefix to the site's own base
  // ('' at the root), so it names where this page is mounted.
  var MOUNT = '/sourcegraph';
  function siteURL(s) { return 'https://' + s.host + s.base + sitePath(); }
  // The current site: the one whose address (or alias) matches this page's
  // host and path, the longest base first; else the first whose domain_suffix
  // matches the host; otherwise the default site.
  function currentSite() {
    if (document.documentElement.dataset.site) return document.documentElement.dataset.site;
    var best = null, bestLen = -1;
    SITES.forEach(function (s) {
      [{ host: s.host, base: s.base }].concat(s.aliases).forEach(function (a) {
        var p = location.pathname;
        if (a.host === location.host && (a.base === '' || p === a.base || p.indexOf(a.base + '/') === 0) && a.base.length > bestLen) { best = s.id; bestLen = a.base.length; }
      });
    });
    if (best) return best;
    var bySuffix = SITES.find(function (s) { return s.suffix && (location.hostname === s.suffix || location.hostname.slice(-(s.suffix.length + 1)) === '.' + s.suffix); });
    return bySuffix ? bySuffix.id : DEP.default_site || (SITES[0] && SITES[0].id) || '';
  }
  function siteOf(id) { return SITES.find(function (s) { return s.id === id; }) || SITES[0]; }
  // The production entry offered on the current site (another site's address
  // for networks that cannot reach this one), or null.
  function productionEntry() {
    var cur = siteOf(currentSite()), e = cur && cur.production, to = e && siteOf(e.site);
    if (!to || to.id !== e.site) return null;
    var url = 'https://' + to.host + to.base;
    var hint = e.hint || {};
    return { url: url, label: e.label || to.label, hint: function () { return t((hint.zh || '').split('{url}').join(url), (hint.en || '').split('{url}').join(url)); } };
  }
  function sitePath() {
    var p = location.pathname;
    if (MOUNT && (p === MOUNT || p.indexOf(MOUNT + '/') === 0)) p = p.slice(MOUNT.length);
    return (p || '/') + location.search + location.hash;
  }
  function siteSwitch() {
    if (SITES.length < 2) return '';
    var cur = currentSite();
    var links = SITES.map(function (s) {
      var on = s.id === cur;
      return '<a href="' + esc(siteURL(s)) + '" class="block rounded-control px-2 py-1.5 hover:bg-sand"' + (on ? ' aria-current="page"' : '') + '>' +
        '<span class="flex items-center justify-between gap-3"><span class="font-medium">' + esc(s.label) + '</span>' + (on ? '<span class="text-[12px] text-muted">' + t('当前', 'current') + '</span>' : '') + '</span>' +
        '<span class="mt-0.5 block text-[11.5px] text-muted">' + esc(s.note) + '</span></a>';
    }).join('');
    return '<div class="group relative">' +
      '<button id="site-switch" type="button" aria-haspopup="true" class="h-8 min-w-8 rounded-control px-2.5 text-[13px] text-muted hover:bg-sand hover:text-ink group-hover:bg-sand group-hover:text-ink" title="' + t('切换站点', 'Switch site') + '">' + esc(siteOf(cur).label) + '</button>' +
      '<div class="invisible absolute right-0 top-full z-40 pt-1 opacity-0 transition-opacity group-focus-within:visible group-focus-within:opacity-100 group-hover:visible group-hover:opacity-100">' +
        '<div class="lift w-[230px] rounded-surface bg-card px-1.5 py-1.5 text-[13px]">' + links +
        '</div></div></div>';
  }
  // A site may recommend another (config/deployment.json "site_notice"): on
  // that site the notice explains the entries, by itself at most once a day
  // (local date), and from the "!" button next to the theme button at any time.
  var NOTICE = DEP.site_notice || null;
  function noticeHere() { return !!(NOTICE && NOTICE.site === currentSite() && siteOf(NOTICE.recommend) && siteOf(NOTICE.recommend).id === NOTICE.recommend); }
  function sgNotice(force) {
    if (!noticeHere() || document.getElementById('sg-notice')) return;
    var key = 'context-sg-notice-day', today = new Date().toDateString(), last = '';
    try { last = localStorage.getItem(key) || ''; } catch (_) {}
    if (!force && last === today) return;
    try { localStorage.setItem(key, today); } catch (_) {}
    var tx = function (v) { return v ? t(v.zh || '', v.en || '') : ''; };
    var entry = function (s) {
      return '<li class="rounded-control bg-ink/[0.03] px-3 py-2.5"><div class="flex flex-wrap items-baseline justify-between gap-x-3"><span class="font-medium">' + esc(s.label) + ' <span class="font-mono text-[12.5px] font-normal text-muted">' + esc(s.host + s.base) + '</span></span><span class="text-[11.5px] text-muted">' + esc(s.note) + '</span></div><p class="mt-1 text-[13px] text-muted">' + esc(tx(s.notice)) + '</p></li>';
    };
    var link = '<a href="' + esc(SOURCE_REPO) + '" target="_blank" rel="noopener noreferrer" class="underline underline-offset-2">';
    var source = SOURCE_REPO && NOTICE.source ? esc(tx(NOTICE.source)).replace('&lt;a&gt;', link).replace('&lt;/a&gt;', '</a>') : '';
    var go = siteOf(NOTICE.recommend);
    var d = document.createElement('dialog');
    d.id = 'sg-notice';
    d.className = 'lift w-[min(92vw,620px)] rounded-float bg-card p-6 text-ink backdrop:bg-ink/20 backdrop:backdrop-blur-sm';
    d.innerHTML = '<h2 class="font-display text-[22px] font-medium">' + esc(tx(NOTICE.title)) + '</h2>' +
      '<div class="mt-4 space-y-3 text-[14px] leading-relaxed">' +
        (NOTICE.intro ? '<p>' + esc(tx(NOTICE.intro)) + '</p>' : '') +
        '<ul class="space-y-2">' + SITES.map(entry).join('') + '</ul>' +
        (NOTICE.outro ? '<p>' + esc(tx(NOTICE.outro)) + '</p>' : '') +
        (source ? '<p class="text-muted">' + source + '</p>' : '') +
      '</div>' +
      '<div class="mt-6 flex justify-end gap-2"><button type="button" data-stay class="rounded-control px-3 py-2 text-[14px] hover:bg-sand">' + esc(tx(NOTICE.stay)) + '</button>' +
        '<a href="' + esc(siteURL(go)) + '" class="rounded-control bg-ink px-3 py-2 text-[14px] text-paper hover:opacity-90">' + esc(tx(NOTICE.go)) + '</a></div>';
    document.body.appendChild(d);
    d.querySelector('[data-stay]').onclick = function () { d.close(); };
    d.addEventListener('close', function () { d.remove(); });
    d.onclick = function (e) { if (e.target === d) d.close(); };
    d.showModal();
  }

  function renderHeader() {
    var host = document.getElementById('site-header');
    if (!host) return;
    var active = document.body.dataset.page;
    var u = user();
    var nav = NAV.map(function (n) {
      var on = n.key === active;
      return '<a href="' + n.href + '"' + (n.external ? ' target="_blank" rel="noopener noreferrer"' : '') + ' class="px-2.5 py-1 text-[13.5px] transition-colors ' + (on ? 'text-ink' : 'text-muted hover:text-ink') + '"' + (on ? ' aria-current="page"' : '') + '>' + t(n.zh, n.en) + (n.external ? '<span class="sr-only">' + t('（新窗口打开）', ' (opens in a new window)') + '</span><svg viewBox="0 0 12 12" class="ml-0.5 inline h-2.5 w-2.5 -translate-y-px align-baseline" fill="none" stroke="currentColor" stroke-width="1.4" aria-hidden="true"><path d="M4 2h6v6M10 2 3 9"/></svg>' : '') + '</a>';
    }).join('');
    var account = u
      ? '<details id="account" class="relative"><summary class="grid h-8 w-8 cursor-pointer list-none place-items-center rounded-full hover:bg-sand" title="' + esc(u.name) + '" aria-label="' + esc(u.name) + '">' +
          avatar(u) + '</summary>' +
          '<div class="lift absolute right-0 z-40 mt-2 w-[200px] max-w-[200px] rounded-surface bg-card px-3 py-1.5 text-[13px]">' +
            '<div class="px-2 pb-2 pt-1.5"><div class="flex min-w-0 items-baseline gap-1.5"><span class="truncate font-medium">' + esc(u.name) + '</span><span class="shrink-0 text-[12px] font-normal text-muted">· ' + t(u.role === 'admin' ? '管理员' : '普通用户', u.role === 'admin' ? 'Admin' : 'User') + '</span></div><div class="truncate font-mono text-[12px] text-muted" title="' + esc(u.email) + '">' + esc(u.email) + '</div></div>' +
            '<a href="/sourcegraph/user-settings" class="block rounded-control px-2 py-1.5 hover:bg-sand">'+t('用户设置','User settings')+'</a>' +
            '<a href="/sourcegraph/repos" class="block rounded-control px-2 py-1.5 hover:bg-sand">' + t(canManage() ? '管理仓库' : '浏览仓库', canManage() ? 'Manage repositories' : 'Browse repositories') + '</a>' +
            (canManage() ? '<a href="/sourcegraph/users" class="block rounded-control px-2 py-1.5 hover:bg-sand"' + (active === 'users' ? ' aria-current="page"' : '') + '>' + t('管理用户', 'Manage users') + '</a><a href="/sourcegraph/settings" class="block rounded-control px-2 py-1.5 hover:bg-sand"' + (active === 'settings' ? ' aria-current="page"' : '') + '>' + t('系统设置', 'System settings') + '</a>' : '') +
            '<button id="logout" class="block w-full rounded-control px-2 py-1.5 text-left hover:bg-sand">' + t('退出登录', 'Sign out') + '</button>' +
          '</div></details>'
      : '<button id="login" class="rounded-control bg-ink px-3 py-1 text-[13px] font-medium text-paper hover:opacity-90">' + t('登录', 'Sign in') + '</button>';

    var minimal = document.body.dataset.header === 'minimal';
    var tools =
          (noticeHere() ? '<button id="site-notice" type="button" class="grid h-8 w-8 place-items-center rounded-control text-muted hover:bg-sand hover:text-ink" aria-label="' + t('站点说明', 'About this site') + '" title="' + t('站点说明', 'About this site') + '"><span class="grid h-[18px] w-[18px] place-items-center rounded-full border border-current text-[12px] font-semibold leading-none">!</span></button>' : '') +
          '<button id="theme" class="grid h-8 w-8 place-items-center rounded-control text-muted hover:bg-sand hover:text-ink" aria-label="' + t('切换深浅色', 'Toggle theme') + '" title="' + t('切换深浅色', 'Toggle theme') + '">' + (isDark() ? ICON.sun : ICON.moon) + '</button>' +
          (SOURCE_REPO ? '<a id="source-repo" href="' + esc(SOURCE_REPO) + '" target="_blank" rel="noopener" class="hidden h-8 w-8 place-items-center rounded-control text-muted hover:bg-sand hover:text-ink sm:grid" aria-label="' + t('源代码仓库', 'Source repository') + '" title="' + t('源代码仓库', 'Source repository') + '">' + ICON.source + '</a>' : '') +
          siteSwitch() +
          '<button id="lang" class="h-8 min-w-8 rounded-control px-2.5 text-[13px] text-muted hover:bg-sand hover:text-ink" title="' + t('Switch to English', '切换到中文') + '">' + (lang() === 'zh' ? 'EN' : '中文') + '</button>';
    // The portal page carries only the brand and the shared theme and language switches.
    if (minimal) host.innerHTML =
      '<header class="relative z-30">' +
      '<div class="flex h-[60px] items-center justify-between px-4 sm:px-8">' +
        '<a href="/" class="flex items-center gap-2.5 text-[15px] font-semibold tracking-[-0.01em]">' + BRAND_MARK + '<span>Context for AI</span><span class="rounded-[4px] px-1.5 py-px font-mono text-[10px] font-medium leading-4 tracking-[0.08em] text-muted ring-1 ring-inset ring-ink/15">LABS</span></a>' +
        '<div class="flex items-center gap-1">' + tools + '</div>' +
      '</div></header>';
    else host.innerHTML =
      '<header class="sticky top-0 z-30 bg-paper">' +
      '<div class="mx-auto flex h-[60px] max-w-page items-center justify-between px-4 sm:px-8 md:grid md:grid-cols-[1fr_auto_1fr]">' +
        '<a href="' + esc(SITE_HOME) + '" class="flex items-center gap-2.5 justify-self-start text-[15px] font-semibold tracking-[-0.01em]" aria-label="' + esc(BRAND) + '">' + BRAND_MARK +
          '<span class="whitespace-nowrap">' + esc(BRAND) + '</span></a>' +
        '<nav class="hidden items-center md:flex">' + nav + '</nav>' +
        '<div class="flex items-center gap-1 justify-self-end">' +
          tools + '<span class="w-1"></span>' + account +
        '</div>' +
      '</div>' +
      '<nav class="flex justify-center gap-2 overflow-x-auto px-3 pb-2 text-[15px] md:hidden">' + nav.replace(/text-\[13\.5px\]/g, 'md:text-[13.5px]') + '</nav>' +
      '</header>';

    host.querySelector('#theme').onclick = toggleTheme;
    var notice = host.querySelector('#site-notice');
    if (notice) notice.onclick = function () { sgNotice(true); };
    host.querySelector('#lang').onclick = function () {
      toggleLang();
      renderHeader(); applyLang(); footer(); document.dispatchEvent(new Event('langchange'));
    };
    var login = host.querySelector('#login');
    if (login) login.onclick = function () { requireLogin(location.pathname + location.search + location.hash); };
    var menu = host.querySelector('#account');
    if (menu && matchMedia('(hover: hover)').matches) {
      var timer;
      menu.addEventListener('mouseenter', function () { clearTimeout(timer); menu.open = true; });
      menu.addEventListener('mouseleave', function () { timer = setTimeout(function () { if (!menu.contains(document.activeElement)) menu.open = false; }, 150); });
      menu.addEventListener('focusin', function () { clearTimeout(timer); });
      menu.addEventListener('focusout', function (e) { if (!menu.contains(e.relatedTarget)) menu.open = false; });
    }
    if (menu) menu.addEventListener('keydown', function (e) { if (e.key === 'Escape') { e.preventDefault(); menu.open = false; menu.querySelector('summary').focus(); } });
    var logout = host.querySelector('#logout');
    if (logout) logout.onclick = async function () { logout.disabled = true; try { await API.request('/auth/logout', { method: 'POST' }); await API.loadSession(); renderHeader(); toast(t('已退出登录', 'Signed out')); } catch (e) { toast(e.message, 'bad'); } finally { logout.disabled = false; } };
  }

  function requireLogin(returnTo) {
    if (typeof returnTo === 'function') { if (user()) { returnTo(); return; } returnTo = location.pathname + location.search + location.hash; }
    var target = new URL(returnTo || location.href, document.baseURI);
    if (target.origin !== location.origin || !target.pathname.startsWith('/sourcegraph/')) target = new URL('/sourcegraph/', location.origin);
    if (target.hash === '#new') { target.searchParams.set('new', '1'); target.hash = ''; }
    location.href = '/sourcegraph/login?return=' + encodeURIComponent(target.pathname + target.search + target.hash);
  }

  function toast(msg, kind) {
    var el = document.createElement('div');
    el.className = 'lift fade-in fixed bottom-6 left-1/2 z-50 -translate-x-1/2 rounded-float bg-card px-4 py-2.5 text-[13px] ' + (kind === 'bad' ? 'text-danger' : '');
    el.textContent = msg;
    document.body.appendChild(el);
    setTimeout(function () { el.remove(); }, 2200);
  }

  function copy(text, okMsg) {
    var done = function () { toast(okMsg || t('已复制', 'Copied')); };
    if (navigator.clipboard) navigator.clipboard.writeText(text).then(done, function () { toast(t('复制失败，请手动选择', 'Copy failed, select manually'), 'bad'); });
    else { var field = document.createElement('textarea'); field.value = text; field.style.position = 'fixed'; field.style.opacity = '0'; document.body.appendChild(field); field.select(); try { if (!document.execCommand('copy')) throw new Error('copy'); done(); } catch (_) { toast(t('复制失败，请手动选择', 'Copy failed, select manually'), 'bad'); } field.remove(); }
  }

  // Status is a dot plus words. Only an in-progress state is blue.
  var STATUS = {
    ready: ['text-ok', '可查询', 'Searchable'],
    stale: ['text-warn', '更新失败，旧版本可查', 'Update failed, older version searchable'],
    preparing: ['dot-live', '首次准备中', 'Preparing'],
    disabled: ['text-muted/60', '已停用', 'Disabled'],
    succeeded: ['text-ok', '成功', 'Succeeded'],
    failed: ['text-danger', '失败', 'Failed'],
    blocked: ['text-warn', '无法访问仓库', 'No repository access'],
    running: ['dot-live', '运行中', 'Running'],
    queued: ['text-muted/60', '排队中', 'Queued'],
    canceled: ['text-muted/60', '已取消', 'Canceled'],
    cancelled: ['text-muted/60', '已取消', 'Canceled'],
    pending: ['text-muted/60', '尚未准备', 'Not prepared'],
    missing: ['text-danger', '需要重新同步', 'Needs resync'],
    deleted: ['text-muted/60', '已标记删除', 'Marked for deletion'],
  };
  var validTime = function (x) { return !!x && !String(x).startsWith('0001-') && Number.isFinite(Date.parse(x)); };
  // Shared display model over a catalog row or an availability record (which also carries versions and jobs).
  var Repo = {
    indexed: function (v) { return typeof v.indexed === 'boolean' ? v.indexed : v.shards > 0; },
    head: function (r) { var bs = (r.policy && r.policy.branches) || [], h = r.heads || {}; var b = (r.policy?.default_branch && h[r.default_branch] ? r.default_branch : null) || bs.find(function (x) { return h[x]; }) || Object.keys(h)[0]; return b ? { branch: b, commit: h[b] } : null; },
    versions: function (r) { return (r.versions || []).filter(Repo.indexed).sort(function (a, b) { return Date.parse(b.committer_time) - Date.parse(a.committer_time); }); },
    servable: function (r) { var vs = Repo.versions(r), h = Repo.head(r); return (h && vs.find(function (v) { return v.commit === h.commit; })) || vs[0] || null; },
    jobs: function (r) { return (r.jobs || []).slice().sort(function (a, b) { return Date.parse(b.created_at) - Date.parse(a.created_at); }); },
    recoveredAt: function (r, j) {
      if (!j || j.state !== 'failed') return null;
      var group = j.group || '', end = Date.parse(j.updated_at);
      if (!Number.isFinite(end)) return null;
      if (j.kind === 'sync') {
        var c = (r.sync_checks || {})[group];
        if (c && !c.error && Date.parse(c.checked_at) > end) return c.checked_at;
      }
      // Index and prepare both build an index: either one recovers the other.
      var builds = { index: true, prepare: true };
      if (builds[j.kind] && j.commit) {
        var scope = group ? ((r.scopes || {})[group] || {}).versions : r.versions;
        var built = (scope || []).filter(function (v) { return v.commit === j.commit && Repo.indexed(v) && validTime(v.observed_at); })[0];
        if (built) return built.observed_at;
      }
      var later = (r.jobs || []).filter(function (v) {
        return v.state === 'succeeded' && (v.group || '') === group && (v.kind === j.kind || (builds[j.kind] && builds[v.kind])) &&
          (j.kind === 'sync' || (j.commit && v.commit === j.commit)) && Date.parse(v.updated_at) > end;
      }).sort(function (a,b) { return Date.parse(b.updated_at)-Date.parse(a.updated_at); });
      return later.length ? later[0].updated_at : null;
    },
    currentJobs: function (r) {
      return Repo.jobs(r).filter(function (j) { return !Repo.recoveredAt(r, j); });
    },
    latestCheck: function (r) {
      return Object.entries(r.sync_checks || {}).map(function (entry) { return Object.assign({group:entry[0]},entry[1]); })
        .filter(function (c) { return validTime(c.checked_at); })
        .sort(function (a,b) { return Date.parse(b.checked_at)-Date.parse(a.checked_at); })[0];
    },
    state: function (r) {
      if (r.deleted) return 'deleted';
      if (!r.enabled) return 'disabled';
      if (r.storage_missing) return 'missing';
      var jobs = Repo.currentJobs(r), last = jobs[0], h = Repo.head(r);
      var running = jobs.some(function (j) { return j.state === 'queued' || j.state === 'running'; });
      var published = (r.published_index_count || 0) > 0 || Repo.versions(r).length > 0;
      if (published) return last && last.state === 'failed' && !(h && Repo.versions(r).some(function (v) { return v.commit === h.commit; })) ? 'stale' : 'ready';
      if (running) return 'preparing';
      return last && last.state === 'failed' ? (window.API && API.isAccess(last.error) ? 'blocked' : 'failed') : 'pending';
    },
  };
  // HH:MM today, otherwise MM-DD HH:MM.
  function clock(x) {
    if (!validTime(x)) return '-';
    var d = new Date(x), now = new Date(), p = function (n) { return String(n).padStart(2, '0'); };
    var hm = p(d.getHours()) + ':' + p(d.getMinutes());
    return d.toDateString() === now.toDateString() ? hm : (d.getFullYear() === now.getFullYear() ? '' : d.getFullYear() + '-') + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + hm;
  }
  function status(state) {
    var m = STATUS[state] || ['text-muted', state, state];
    return '<span class="inline-flex items-center gap-1.5 whitespace-nowrap text-[13px]"><span class="dot ' + m[0] + '"></span>' + t(m[1], m[2]) + '</span>';
  }

  function short(s) { return s ? s.slice(0, 8) : '-'; }

  // number-roll: renders digits as sliding strips; call again with a new value to roll.
  function roll(el, text) {
    text = String(text);
    var prev = el.dataset.roll || '';
    var shape = function (s) { return s.replace(/\d/g, '0'); };
    if (shape(prev) !== shape(text) || !el.querySelector('.roll')) {
      el.innerHTML = '<span class="roll">' + text.split('').map(function (ch) {
        if (!/\d/.test(ch)) return '<span>' + esc(ch) + '</span>';
        return '<span class="roll-d"><span class="roll-v">0</span><span class="roll-s" aria-hidden="true" style="transform:translateY(0)"></span></span>';
      }).join('') + '</span>';
      el.getBoundingClientRect();
    }
    var strips = el.querySelectorAll('.roll-s'), values = el.querySelectorAll('.roll-v'), k = 0;
    text.split('').forEach(function (ch) { if (/\d/.test(ch)) { strips[k].style.transform = 'translateY(' + (-+ch) + 'em)'; values[k].textContent = ch; k++; } });
    el.dataset.roll = text;
  }

  var SKILL = DEP.skill || {};
  function footer() {
    var host = document.getElementById('site-footer');
    if (!host) return;
    host.innerHTML = '<footer class="mt-24 border-t rule"><div class="mx-auto flex max-w-page flex-wrap items-center gap-x-6 gap-y-2 px-4 py-8 text-[13px] text-muted sm:px-8">' +
      '<span class="flex items-center gap-2 text-ink">' + MARK + esc(DEP.brand || 'Sourcegraph') + '</span>' +
      (SKILL.market_url ? '<a class="hover:text-ink" href="' + esc(SKILL.market_url) + '" target="_blank" rel="noopener noreferrer">Skills</a>' : '') +
      '<a class="hover:text-ink" href="/sourcegraph/connect#mcp">MCP</a><a class="hover:text-ink" href="/sourcegraph/connect#bash">CLI</a><a class="hover:text-ink" href="/sourcegraph/connect#http">HTTP</a>' +
      '<span class="flex w-full items-center gap-x-6 sm:ml-auto sm:w-auto"><a class="hover:text-ink" href="/sourcegraph/connect#private-deployment">' + t('私有化部署', 'Private deployment') + '</a>' + (DEP.credit ? '<span>' + esc(DEP.credit) + '</span>' : '') + '</span>' +
      '</div></footer>';
  }

  // Visibility and management of one repository row (catalog or availability).
  function isPublic(r) { return !r || r.public_read !== false; }
  function canManageRepo(r) { return canManage() || !!(r && r.can_manage); }
  // A small gray tag beside a repository title when the caller cannot manage it.
  function noPermissionTag(r) {
    if (canManageRepo(r)) return '';
    return '<span class="ml-2 inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded bg-ink/[0.06] px-1.5 py-0.5 align-middle font-sans text-[11.5px] font-normal text-muted" title="' + t('你可以查看，但不能修改设置或执行维护', 'You can view it but not change settings or run maintenance') + '">' + ICON.lock + t('无权限', 'No permission') + '</span>';
  }
  // Why a repository's automatic updates are paused (cards and the details page).
  function updatesPausedText(p) {
    var at = p.at ? ' · ' + clock(p.at) : '';
    return t('已暂停更新', 'Updates paused') + at;
  }
  // Tag chips; tags are visible to everyone who can see the repository.
  function tagChips(tags, cls) {
    if (!tags || !tags.length) return '';
    return '<div class="' + (cls || '') + ' flex flex-wrap gap-1.5">' + tags.map(function (tag) { return '<span class="rounded-full bg-ink/[0.06] px-2 py-0.5 text-[12px] text-muted" data-tag-chip="' + esc(tag) + '">' + esc(tag) + '</span>'; }).join('') + '</div>';
  }
  // Update state of a repository: paused or manual only.
  function webhookLine(r, cls) {
    if (r.updates_paused) return '<p class="' + cls + ' text-warn">' + esc(updatesPausedText(r.updates_paused)) + '</p>';
    if (r.manual_updates) return '<p class="' + cls + ' text-muted">' + esc(t('不自动更新（仅手动）：定时检查不触发，需要时点「检查更新」', 'Not updated automatically (manual only): no scheduled checks; use Check for updates')) + '</p>';
    return '';
  }
  // A small spinning indicator for buttons that are busy.
  function spinner(cls) { return '<svg viewBox="0 0 16 16" class="' + (cls || 'mr-1.5 inline h-3.5 w-3.5') + ' animate-spin align-[-2px]" fill="none" aria-hidden="true"><circle cx="8" cy="8" r="6" stroke="currentColor" stroke-opacity=".25" stroke-width="2"/><path d="M14 8a6 6 0 0 0-6-6" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>'; }
  // Puts a button into a busy state (disabled, spinner, step text); returns a restore function.
  function busyButton(b, text) {
    if (!b) return function () {};
    if (!b.dataset.idleHtml) b.dataset.idleHtml = b.innerHTML;
    b.disabled = true; b.setAttribute('aria-busy', 'true'); b.innerHTML = spinner() + esc(text);
    return function () { b.disabled = false; b.removeAttribute('aria-busy'); if (b.dataset.idleHtml) { b.innerHTML = b.dataset.idleHtml; delete b.dataset.idleHtml; } };
  }
  // Repository badges and actions of a code host integration; none here.
  function appInstallTag() { return ''; }
  function bindAppInstallTags() {}
  // Bubble tips for elements with data-tip: shown 0.5 s after the pointer
  // rests on them (or at once on keyboard focus), hidden on leave, scroll,
  // click or Escape. Faster and better placed than the native title.
  (function () {
    var bubble = null, timer = null, current = null;
    function hide() { clearTimeout(timer); timer = null; current = null; if (bubble) bubble.hidden = true; }
    function show(el) {
      if (!document.body.contains(el)) return;
      if (!bubble) {
        bubble = document.createElement('div');
        bubble.id = 'app-tip'; bubble.setAttribute('role', 'tooltip');
        bubble.className = 'pointer-events-none fixed z-[60] max-w-[280px] rounded-control bg-ink px-2.5 py-1.5 text-[12.5px] leading-snug text-paper shadow-lg';
        document.body.appendChild(bubble);
      }
      bubble.textContent = el.dataset.tip; bubble.hidden = false;
      var r = el.getBoundingClientRect(), b = bubble.getBoundingClientRect();
      var left = Math.min(Math.max(8, r.left + r.width / 2 - b.width / 2), window.innerWidth - b.width - 8);
      var top = r.top - b.height - 8 < 8 ? r.bottom + 8 : r.top - b.height - 8;
      bubble.style.left = left + 'px'; bubble.style.top = top + 'px';
    }
    function target(e) { return e.target && e.target.closest ? e.target.closest('[data-tip]') : null; }
    document.addEventListener('mouseover', function (e) {
      var el = target(e);
      if (el === current) return;
      hide();
      if (!el) return;
      current = el;
      timer = setTimeout(function () { show(el); }, 500);
    });
    document.addEventListener('mouseout', function (e) { var el = target(e); if (el && el === current && !el.contains(e.relatedTarget)) hide(); });
    document.addEventListener('focusin', function (e) { var el = target(e); if (el) { hide(); current = el; show(el); } });
    document.addEventListener('focusout', hide);
    document.addEventListener('click', hide, true);
    document.addEventListener('keydown', function (e) { if (e.key === 'Escape') hide(); });
    window.addEventListener('scroll', hide, true);
  })();

  window.App = { site: currentSite, productionEntry: productionEntry, siteURL: function (id) { return siteURL(SITES.find(function (s) { return s.id === id; })); }, ready: API.ready, canManage: canManage, isPublic: isPublic, canManageRepo: canManageRepo, noPermissionTag: noPermissionTag, refreshSiteName: loadSiteName, spinner: spinner, busyButton: busyButton, appInstallTag: appInstallTag, bindAppInstallTags: bindAppInstallTags, webhookLine: webhookLine, tagChips: tagChips, updatesPausedText: updatesPausedText, t: t, lang: lang, toggleLang: toggleLang, user: user, esc: esc, applyLang: applyLang, requireLogin: requireLogin, toast: toast, copy: copy, status: status, short: short, roll: roll, Repo: Repo, clock: clock, validTime: validTime, ICON: ICON, MARK: MARK, isDark: isDark };

  document.addEventListener('DOMContentLoaded', function () {
    fillDeployment(); renderHeader(); footer(); applyLang(); sgNotice(); loadSiteName();
    API.ready.then(function () { renderHeader(); document.dispatchEvent(new Event('app:auth')); });
    document.addEventListener('app:auth', renderHeader);
    document.addEventListener('click', function (e) {
      document.querySelectorAll('details[open]').forEach(function (d) { if (!d.contains(e.target)) d.removeAttribute('open'); });
    });
  });
})();
