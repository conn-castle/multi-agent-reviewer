import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';

const escape = (value) => String(value).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;').replaceAll('"', '&quot;');

export async function writeIndex(directory, { revision, dirty, mode, only, viewports, entries, failures }) {
  const rows = entries.map((row) => `
<article id="${escape(row.id)}" data-image="${escape(row.image)}">
  <a class="thumbnail" href="${escape(row.image)}"><img alt="${escape(row.id)}" loading="lazy" width="240" height="150"></a>
  <div><a class="image-id" href="#${escape(row.id)}">${escape(row.id)}</a>
    <p>${escape(row.title)} · ${escape(row.renderedRoute)} · ${row.width} × ${row.height}</p>
    <a href="${escape(row.image)}">Open PNG</a></div>
</article>`).join('');
  const errors = failures.length ? `
<details open><summary>${failures.length} failed captures or fixture errors</summary>
<ul>${failures.map(({ scenario, viewport, error }) =>
  `<li><strong>${escape([scenario, viewport].filter(Boolean).join('/'))}</strong><pre>${escape(error)}</pre></li>`).join('')}</ul></details>` : '';
  const label = { layout: 'Layout review', full: 'Full state matrix', targeted: 'Filtered screenshots' }[mode];
  const resolutions = Object.entries(viewports).map(([size, { width, height }]) => `${size} ${width} × ${height}`).join(' · ');
  await writeFile(join(directory, 'index.html'), `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>MAR screenshots</title>
<style>
body{font:16px/1.5 system-ui,sans-serif;color:#202326;background:#f8f9fa;max-width:1050px;margin:24px auto;padding:0 16px}
a{color:#125383}p{overflow-wrap:anywhere}input{font:inherit;width:min(90%,640px);padding:6px}
article{display:flex;gap:16px;align-items:center;padding:12px;margin:10px 0;background:white;border:1px solid #ccd3d9}
article[hidden]{display:none}article:target{outline:3px solid #125383}img{max-width:100%;object-fit:contain;object-position:top left}
.image-id{overflow-wrap:anywhere;font-family:monospace}pre{white-space:pre-wrap;overflow-wrap:anywhere}details{margin:1rem 0}
@media(max-width:650px){article{display:block}}
</style></head><body>
<h1>MAR screenshots · ${label}</h1>
<p>Commit <code>${escape(revision)}</code>${dirty ? ' · working tree changes included' : ''}${only ? ' · filter ' + escape(only) : ''}</p>
<p>${resolutions} · <a href="manifest.json">JSON manifest</a></p>
<label for="filter">Search by ID, page, or viewport</label><br>
<input id="filter" type="search" autofocus><p id="count" aria-live="polite">${entries.length} images</p>
${errors}
<main>${rows}</main>
<script>
const query = document.querySelector('#filter');
const articles = [...document.querySelectorAll('article')];
const thumbnails = new IntersectionObserver((rows, observer) => {
  for (const row of rows) if (row.isIntersecting) {
    row.target.querySelector('img').src = row.target.dataset.image;
    observer.unobserve(row.target);
  }
});
for (const article of articles) thumbnails.observe(article);
query.addEventListener('input', () => {
  const terms = query.value.trim().toLowerCase().split(/\\s+/);
  let visible = 0;
  for (const article of articles) {
    article.hidden = !terms.every(term => article.textContent.toLowerCase().includes(term));
    if (!article.hidden) visible++;
  }
  document.querySelector('#count').textContent = visible + ' of ' + articles.length + ' images';
});
</script></body></html>\n`);
}
