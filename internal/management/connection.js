// Progressive enhancement: code-entry forms remain ordinary CSRF-protected POSTs.
// Poll only while waiting, never replace a form containing an authorization code.
(() => {
  let timer;
  const status = () => document.querySelector('#connection-status, #license-status');
  const schedule = () => {
    clearTimeout(timer);
    if (status()?.dataset.poll === 'true') timer = setTimeout(update, 2000);
  };
  async function update() {
    const current = status();
    if (!current || current.querySelector('input[name="response"]')) return;
    try {
      const response = await fetch(location.href, {credentials: 'same-origin', cache: 'no-store', signal: AbortSignal.timeout(10000)});
      if (!response.ok || response.redirected) throw new Error('status unavailable');
      const page = new DOMParser().parseFromString(await response.text(), 'text/html');
      const next = page.getElementById(current.id);
      if (!next) throw new Error('session unavailable');
      document.getElementById('connection-network').textContent = '';
      if (current.innerHTML !== next.innerHTML || current.dataset.poll !== next.dataset.poll) current.replaceWith(next);
    } catch {
      document.getElementById('connection-network').textContent = 'Status is temporarily unavailable. Retrying automatically; you can also refresh this page.';
    }
    schedule();
  }
  document.addEventListener('submit', event => {
    if (!event.target.closest('#connection-status, #license-status')) return;
    clearTimeout(timer);
    const button = event.submitter;
    if (button) { button.disabled = true; button.textContent = 'Submitting…'; }
  });
  schedule();
})();
