// Repository dot field for the status page: one canvas dot matrix (the
// homepage field's pitch and radius) that fills its width and a target
// height. Each repository is a lit rectangle whose dot count follows its disk
// usage — at least one dot, with sizes above 2 GiB compressed band by band —
// on a faint background of the same dots. A shared bubble shows a repository
// on hover and stays, with working links, once the repository is clicked.
(function () {
  'use strict';
  var PITCH = 9, R = 1.45, GiB = Math.pow(2, 30), MiB = Math.pow(2, 20);
  // [upper bound, bytes per dot]: each band has a quarter of the resolution of the one before.
  var BANDS = [[2 * GiB, 64 * MiB], [8 * GiB, 256 * MiB], [32 * GiB, GiB], [Infinity, 4 * GiB]];
  function weight(bytes) {
    var n = 0, lo = 0;
    for (var i = 0; i < BANDS.length && bytes > lo; i++) { n += (Math.min(bytes, BANDS[i][0]) - lo) / BANDS[i][1]; lo = BANDS[i][0]; }
    return Math.max(1, n);
  }
  function css(name) { return getComputedStyle(document.documentElement).getPropertyValue(name).trim(); }
  function color(name, alpha) { return 'oklch(' + css(name) + (alpha === undefined ? '' : ' / ' + alpha) + ')'; }

  // Near-square blocks packed on a skyline across a fixed number of columns,
  // with a one-dot gutter; dot counts are scaled so the blocks fill about
  // 60% of cols x rows (the rest is gutter and background).
  function pack(items, cols, rows) {
    var base = items.reduce(function (t, it) { return t + weight(it.bytes); }, 0) || 1;
    var k = Math.max(1, cols * rows * 0.6 / base);
    var blocks = items.map(function (it) {
      var n = Math.max(1, Math.round(weight(it.bytes) * k));
      var w = Math.min(cols, Math.max(1, Math.round(Math.sqrt(n * 1.6))));
      return { it: it, n: n, w: w, h: Math.ceil(n / w) };
    }).sort(function (a, b) { return b.h - a.h || b.n - a.n; });
    var sky = new Array(cols).fill(0);
    blocks.forEach(function (b) {
      var best = 0, bestY = Infinity;
      for (var x = 0; x + b.w <= cols; x++) {
        var y = 0;
        for (var j = x; j < x + b.w; j++) y = Math.max(y, sky[j]);
        if (y < bestY) { bestY = y; best = x; }
      }
      b.x = best; b.y = bestY;
      for (var c = best; c < Math.min(cols, best + b.w + 1); c++) sky[c] = bestY + b.h + 1;
    });
    return { blocks: blocks, cols: cols, rows: Math.max(rows, Math.max.apply(null, sky) - 1) };
  }

  // The bubble: one per page.
  var Bubble = (function () {
    var el = null, timer = 0, pinned = null, onClose = null;
    function node() {
      if (el) return el;
      el = document.createElement('div');
      el.setAttribute('role', 'dialog');
      el.className = 'lift pointer-events-none fixed z-50 w-[430px] max-w-[calc(100vw-24px)] rounded-float bg-card p-4 text-[13px] text-ink opacity-0 transition-opacity';
      el.addEventListener('click', function (e) { e.stopPropagation(); });
      el.addEventListener('mouseenter', function () { clearTimeout(timer); });
      document.body.appendChild(el);
      document.addEventListener('click', function () { close(); });
      document.addEventListener('keydown', function (e) { if (e.key === 'Escape') close(); });
      return el;
    }
    function place(p) {
      var b = node(), w = b.offsetWidth || 430, h = b.offsetHeight || 220;
      var x = p.x + 14, y = p.y + 14;
      if (x + w > innerWidth - 12) x = p.x - w - 14;
      if (y + h > innerHeight - 12) y = p.y - h - 14;
      b.style.left = Math.max(12, x) + 'px'; b.style.top = Math.max(12, y) + 'px';
    }
    function show(html, p, interactive) {
      var b = node();
      b.innerHTML = html;
      b.classList.remove('opacity-0'); b.classList.toggle('pointer-events-none', !interactive);
      b.style.boxShadow = interactive ? '0 0 0 1px ' + color('--live', 0.55) + ', 0 14px 36px ' + color('--ink', 0.16) : '';
      place(p);
    }
    function hide() { if (el) { el.classList.add('opacity-0'); el.classList.add('pointer-events-none'); } }
    function close() {
      clearTimeout(timer);
      var f = onClose; pinned = null; onClose = null; hide();
      if (f) f();
    }
    return {
      hover: function (html, p) { if (pinned) return; clearTimeout(timer); timer = setTimeout(function () { show(html(), p, false); }, 120); },
      move: function (p) { if (!pinned && el && !el.classList.contains('opacity-0')) place(p); },
      leave: function () { if (pinned) return; clearTimeout(timer); hide(); },
      pin: function (key, html, p, closed) { close(); pinned = key; onClose = closed; show(html(), p, true); },
      pinned: function () { return pinned; },
      close: close
    };
  })();

  // items: [{key, bytes, health: ok|partial|failed|unknown, html: function(dots)}]
  function mount(host, items, opts) {
    opts = opts || {};
    var cv = document.createElement('canvas');
    cv.className = 'block';
    host.appendChild(cv);
    var st = { L: null, cell: null, focus: null };
    function layout() {
      var cols = Math.max(20, Math.floor(host.clientWidth / PITCH));
      st.L = pack(items, cols, opts.rows || 16);
      var dpr = devicePixelRatio || 1;
      cv.width = cols * PITCH * dpr; cv.height = st.L.rows * PITCH * dpr;
      cv.style.width = cols * PITCH + 'px'; cv.style.height = st.L.rows * PITCH + 'px';
      st.cell = new Int32Array(cols * st.L.rows).fill(-1);
      st.L.blocks.forEach(function (b, bi) { for (var k = 0; k < b.n; k++) st.cell[(b.y + Math.floor(k / b.w)) * cols + b.x + k % b.w] = bi; });
      if (opts.onScale) {
        var dots = st.L.blocks.reduce(function (t, b) { return t + b.n; }, 0), bytes = items.reduce(function (t, it) { return t + it.bytes; }, 0);
        opts.onScale(dots ? bytes / dots : 0);
      }
      if (opts.focusKey) st.focus = st.L.blocks.findIndex(function (b) { return b.it.key === opts.focusKey; });
      draw();
    }
    function draw() {
      var c = cv.getContext('2d'), dpr = devicePixelRatio || 1, L = st.L;
      c.setTransform(dpr, 0, 0, dpr, 0, 0); c.clearRect(0, 0, cv.width, cv.height);
      var faint = color('--ink', 0.1), live = color('--live');
      var tone = { ok: color('--ink', 0.78), partial: color('--warn'), blocked: color('--warn'), failed: color('--danger'), unknown: color('--muted', 0.5) };
      var f = st.focus === null || st.focus < 0 ? -1 : st.focus;
      for (var y = 0; y < L.rows; y++) for (var x = 0; x < L.cols; x++) {
        var bi = st.cell[y * L.cols + x], fill = faint, r = R;
        c.globalAlpha = 1;
        if (bi >= 0) {
          if (bi === f) { fill = live; r = R * 1.25; }
          else { fill = tone[L.blocks[bi].it.health] || tone.unknown; if (f >= 0) c.globalAlpha = 0.28; }
        }
        c.beginPath(); c.fillStyle = fill; c.arc(x * PITCH + PITCH / 2, y * PITCH + PITCH / 2, r, 0, 2 * Math.PI); c.fill();
      }
      c.globalAlpha = 1;
    }
    function pick(e) {
      var rc = cv.getBoundingClientRect(), x = Math.floor((e.clientX - rc.left) / PITCH), y = Math.floor((e.clientY - rc.top) / PITCH);
      return x < 0 || y < 0 || x >= st.L.cols || y >= st.L.rows ? -1 : st.cell[y * st.L.cols + x];
    }
    var hovered = -1;
    cv.addEventListener('mousemove', function (e) {
      if (Bubble.pinned()) return;
      var bi = pick(e), p = { x: e.clientX, y: e.clientY };
      cv.style.cursor = bi >= 0 ? 'pointer' : '';
      if (bi === hovered) { if (bi >= 0) Bubble.move(p); return; }
      hovered = bi; st.focus = bi >= 0 ? bi : null; draw();
      if (bi >= 0) { var b = st.L.blocks[bi]; Bubble.hover(function () { return b.it.html(b.n, false); }, p); } else Bubble.leave();
    });
    cv.addEventListener('mouseleave', function () { if (Bubble.pinned()) return; hovered = -1; st.focus = null; draw(); Bubble.leave(); });
    cv.addEventListener('click', function (e) {
      e.stopPropagation();
      var bi = pick(e);
      if (bi < 0) { Bubble.close(); return; }
      var b = st.L.blocks[bi];
      if (Bubble.pinned() === b.it.key) { Bubble.close(); return; }
      Bubble.pin(b.it.key, function () { return b.it.html(b.n, true); }, { x: e.clientX, y: e.clientY }, function () { st.focus = null; hovered = -1; draw(); if (opts.onUnpin) opts.onUnpin(); });
      st.focus = bi; draw();
      if (opts.onPin) opts.onPin(b.it.key);
    });
    var ro = new ResizeObserver(layout); ro.observe(host);
    new MutationObserver(draw).observe(document.documentElement, { attributes: true, attributeFilter: ['class'] });
    layout();
    return { redraw: draw, destroy: function () { ro.disconnect(); } };
  }

  window.RepoField = { mount: mount, Bubble: Bubble };
})();
