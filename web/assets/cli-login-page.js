// Approves a command-line sign-in. The user types the code their own terminal
// shows (a link with a code from someone else must not be enough), checks
// where the request came from, and the CLI then receives a personal API token.
(function () {
  'use strict';
  const A = window.App, API = window.API, t = A.t, esc = A.esc;
  const box = document.getElementById('cli-login');
  function show(html) { box.innerHTML = html; }
  function done(ok, client) {
    show('<p class="text-[15px]">' + (ok
      ? t('已授权「' + esc(client) + '」。回到命令行即可继续，可以关闭此页。', 'Authorized “' + esc(client) + '”. Return to the command line; you can close this page.')
      : t('已拒绝这次登录。', 'This sign-in was declined.')) + '</p>' +
      (ok ? '<p class="mt-3 text-[13px] text-muted">' + t('令牌 90 天有效，可在「用户设置 → API Tokens」查看或删除。', 'The token is valid for 90 days; view or delete it in User settings → API Tokens.') + '</p>' : ''));
  }
  async function decide(code, approve, client) {
    box.querySelectorAll('button').forEach(b => b.disabled = true);
    try { await API.request('/auth/cli/approve', { method: 'POST', body: { user_code: code, approve } }); done(approve, client); }
    catch (e) { show('<p class="text-danger">' + esc(API.message(e.code, e.message)) + '</p>'); }
  }
  async function lookup(code) {
    try {
      const req = await API.request('/auth/cli/request?code=' + encodeURIComponent(code));
      show('<p class="text-muted">' + t('登录码 ', 'Code ') + '<span class="font-mono text-ink">' + esc(req.user_code) + '</span>' + t('（应与命令行显示的一致）', ' (should match your terminal)') + '</p>' +
        '<p class="mt-2">' + t('设备：', 'Device: ') + '<span class="font-mono">' + esc(req.client) + '</span></p>' +
        '<p class="mt-1 text-[13px] text-muted">' + t('来源地址 ', 'From ') + '<span class="font-mono">' + esc(req.from || '-') + '</span> · ' + t('发起于 ', 'started ') + esc(A.clock(req.started_at)) + '</p>' +
        '<p class="mt-4 rounded-control bg-ink/[0.04] px-3 py-2.5 text-[13px] leading-relaxed text-warn">' + t('只授权你自己刚刚在命令行发起的登录。授权后该命令行将以你的身份（' + esc(A.user().name) + '）访问本站，权限与你的账号相同（包括管理员权限），有效 90 天。', 'Only authorize a sign-in you just started yourself. The command line will act as you (' + esc(A.user().name) + ') on this site with all your permissions, including administration, for 90 days.') + '</p>' +
        '<div class="mt-6 flex gap-2"><button id="approve" class="rounded-control bg-ink px-3.5 py-1.5 text-[13.5px] font-medium text-paper disabled:opacity-40">' + t('授权', 'Authorize') + '</button>' +
        '<button id="deny" class="rounded-control px-3.5 py-1.5 text-[13.5px] hover:bg-sand disabled:opacity-40">' + t('拒绝', 'Decline') + '</button></div>');
      document.getElementById('approve').onclick = () => decide(code, true, req.client);
      document.getElementById('deny').onclick = () => decide(code, false, req.client);
    } catch (e) {
      form(e.code === 'LOGIN_NOT_FOUND' ? t('没有找到这个登录码，或已过期。请核对命令行显示的登录码。', 'No sign-in matches this code, or it expired. Check the code in your terminal.') : API.message(e.code, e.message));
    }
  }
  function form(error) {
    show('<form id="code-form"><label for="code" class="block text-muted">' + t('输入命令行显示的登录码', 'Enter the code shown in your terminal') + '</label>' +
      '<input id="code" autocomplete="off" spellcheck="false" maxlength="9" placeholder="XXXX-XXXX" class="mt-3 block w-full rounded-control bg-ink/[0.04] px-3 py-2 font-mono text-[22px] uppercase tracking-[0.2em] outline-none focus:bg-ink/[0.06]">' +
      (error ? '<p role="alert" class="mt-3 text-[13px] text-danger">' + esc(error) + '</p>' : '') +
      '<button class="mt-5 rounded-control bg-ink px-3.5 py-1.5 text-[13.5px] font-medium text-paper">' + t('继续', 'Continue') + '</button></form>');
    const input = document.getElementById('code');
    input.focus();
    document.getElementById('code-form').onsubmit = e => { e.preventDefault(); const v = input.value.trim().toUpperCase().replace(/^([A-Z]{4})([A-Z]{4})$/, '$1-$2'); if (v) lookup(v); };
  }
  // A link from the CLI carries the code: show the request at once.
  const linked = (new URLSearchParams(location.search).get('code') || '').toUpperCase();
  API.ready.then(() => { if (!A.user()) { A.requireLogin(location.pathname + location.search); return; } if (linked) lookup(linked); else form(''); });
})();
