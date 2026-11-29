#!/usr/bin/env node
// Regenerate checked-in raster assets from the approved SVG using playwright-cli.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {fileURLToPath} from 'node:url';
import {execFileSync} from 'node:child_process';

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const dir = path.join(root, 'internal/branding/assets');
const scratch = fs.mkdtempSync(path.join(os.tmpdir(), 'mar-branding-render-'));
const svg = fs.readFileSync(path.join(dir, 'logo.svg'), 'utf8');
const run = args => execFileSync('playwright-cli', ['-s=branding-assets', ...args], {
  cwd: scratch, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'],
});
run(['open', 'about:blank']);
try {
  const result = run(['--raw', 'run-code', `async page => await page.evaluate(async source => {
    const image = new Image();
    image.src = 'data:image/svg+xml,' + encodeURIComponent(source);
    await image.decode();
    return [16,32,48,180,200].map(size => {
      const canvas = document.createElement('canvas');
      canvas.width = canvas.height = size;
      const ctx = canvas.getContext('2d');
      if (size === 180) { ctx.fillStyle = '#ffffff'; ctx.fillRect(0,0,size,size); }
      ctx.drawImage(image,0,0,size,size);
      return [size,canvas.toDataURL('image/png').split(',')[1]];
    });
  }, ${JSON.stringify(svg)})`]);
  const images = new Map(JSON.parse(result).map(([size,data]) => [size,Buffer.from(data,'base64')]));
  fs.writeFileSync(path.join(dir,'apple-touch-icon.png'),images.get(180));
  fs.writeFileSync(path.join(dir,'github-app-logo.png'),images.get(200));
  const header = Buffer.alloc(6 + 16 * 3);
  header.writeUInt16LE(1,2);
  header.writeUInt16LE(3,4);
  let offset = header.length;
  [16,32,48].forEach((size,i) => {
    const entry = 6 + 16*i;
    header[entry] = header[entry+1] = size;
    header.writeUInt16LE(1,entry+4);
    header.writeUInt16LE(32,entry+6);
    header.writeUInt32LE(images.get(size).length,entry+8);
    header.writeUInt32LE(offset,entry+12);
    offset += images.get(size).length;
  });
  fs.writeFileSync(path.join(dir,'favicon.ico'),Buffer.concat([header,...[16,32,48].map(s=>images.get(s))]));
  console.log('Generated Apple touch icon, GitHub App logo, and favicon ICO.');
} finally {
  try { run(['close']); }
  finally { fs.rmSync(scratch, {recursive: true, force: true}); }
}
