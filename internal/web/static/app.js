// Ask before destructive actions.
document.addEventListener('submit', (e) => {
  const msg = e.target.dataset.confirm;
  if (msg && !window.confirm(msg)) e.preventDefault();
});

// While WhatsApp is linking or connecting, follow its progress without a manual reload.
(() => {
  const body = document.body;
  if (body.dataset.page !== 'connections') return;
  const watched = ['linking', 'connecting', 'disconnected'];
  if (!watched.includes(body.dataset.wa)) return;

  let lastQR = null;
  const codeEl = document.getElementById('pair-code');
  const lastCode = codeEl ? codeEl.textContent.trim() : '';
  const poll = async () => {
    try {
      const res = await fetch('/api/status', { cache: 'no-store' });
      if (!res.ok) return;
      const s = await res.json();
      const wa = s.whatsapp;
      if (wa.state !== body.dataset.wa || (wa.pairCode || '') !== lastCode) {
        window.location.reload();
        return;
      }
      const img = document.getElementById('qr');
      // Load a new code when it changes, or when the first one wasn't ready
      // yet as the page opened.
      const missing = img && (!img.complete || img.naturalWidth === 0);
      if (img && wa.qr && (wa.qr !== lastQR || missing)) {
        if (lastQR !== null || missing) img.src = '/whatsapp/qr.png?v=' + encodeURIComponent(wa.qr);
        lastQR = wa.qr;
      }
    } catch (_) { /* server restarting; try again */ }
  };
  poll();
  setInterval(poll, 2000);
})();

// Offer this device's timezone on the Settings tab.
(() => {
  const btn = document.getElementById('use-device-tz');
  const input = document.getElementById('timezone');
  if (!btn || !input) return;
  let zone = '';
  try { zone = Intl.DateTimeFormat().resolvedOptions().timeZone || ''; } catch (_) { return; }
  if (!zone) return;
  const note = document.getElementById('device-tz-note');
  if (note && zone !== input.value) {
    note.textContent = 'This device is set to ' + zone + '.';
    note.hidden = false;
  }
  btn.hidden = false;
  btn.addEventListener('click', () => {
    input.value = zone;
    input.focus();
    if (note) note.textContent = 'Press Save to switch Heraldo to ' + zone + '.';
  });
})();

// Logs tab: follow new log lines live.
(() => {
  const list = document.getElementById('log');
  if (!list) return;
  const status = document.getElementById('log-status');
  const pauseBtn = document.getElementById('log-pause');
  const problems = document.getElementById('log-problems');
  let after = Number(list.dataset.after || 0);
  let paused = false;
  const max = 1000;

  problems.checked = localStorage.getItem('heraldo-log-problems') === '1';
  const applyFilter = () => {
    list.classList.toggle('problems-only', problems.checked);
    localStorage.setItem('heraldo-log-problems', problems.checked ? '1' : '0');
  };
  problems.addEventListener('change', applyFilter);
  applyFilter();

  pauseBtn.addEventListener('click', () => {
    paused = !paused;
    pauseBtn.textContent = paused ? 'Resume' : 'Pause';
    status.textContent = paused ? 'Paused.' : 'Updating every 2 seconds.';
  });

  const span = (cls, text) => {
    const s = document.createElement('span');
    s.className = cls;
    s.textContent = text;
    return s;
  };
  list.scrollTop = list.scrollHeight;

  const poll = async () => {
    if (paused || document.visibilityState !== 'visible') return;
    try {
      const res = await fetch('/api/logs?after=' + after, { cache: 'no-store' });
      if (res.status === 401) { window.location.reload(); return; }
      if (!res.ok) return;
      const lines = await res.json();
      if (!lines.length) return;
      const atBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 40;
      const empty = list.querySelector('.empty');
      if (empty) empty.remove();
      for (const l of lines) {
        const li = document.createElement('li');
        li.className = 'lvl-' + l.level;
        li.append(span('t', l.time), ' ', span('l', l.level), ' ', span('m', l.msg));
        if (l.attrs) li.append(' ', span('a', l.attrs));
        list.append(li);
        after = l.seq;
      }
      while (list.children.length > max) list.firstElementChild.remove();
      if (atBottom) list.scrollTop = list.scrollHeight;
      status.textContent = 'Updating every 2 seconds.';
    } catch (_) {
      status.textContent = 'Lost contact with Heraldo; retrying…';
    }
  };
  setInterval(poll, 2000);
})();

// Keep the Tasks page current.
if (document.body.dataset.page === 'tasks') {
  setInterval(() => {
    if (document.visibilityState === 'visible') window.location.reload();
  }, 60000);
}
