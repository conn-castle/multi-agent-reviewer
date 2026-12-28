import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { request } from 'node:http'
import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import test from 'node:test'

const script = fileURLToPath(new URL('../scripts/html_review.mjs', import.meta.url))

test('foreground review CLI saves submission but fails incomplete cleanup, preserving cancellation and primary failure', { timeout: 30_000 }, async () => {
  for (const [action, expected, cleanupFails] of [['submit', 0, false], ['submit', 1, true], ['cancel', 2, true], ['failure', 1, true]]) {
    const directory = mkdtempSync(join(tmpdir(), 'review-cleanup-outcome-'))
    const html = join(directory, 'page.html')
    const output = join(directory, 'feedback.json')
    const hook = join(directory, 'fixture-hook.mjs')
    writeFileSync(html, '<html><body><h1>Fixture</h1></body></html>')
    // Replace only the external forwarding boundary, leaving the CLI, real
    // HTTP listener, persistence and cleanup sequencing under test.
    const forwarding = `export async function prepareTailscaleServe() { return { port: 9443, origin: 'https://review.fixture:9443' } }
export async function startTailscaleServe() { return {
  failed: ${action === 'failure' ? "new Promise(resolve => setTimeout(() => resolve(new Error('original forwarding failure')), 30))" : 'new Promise(() => {})'},
  close() { ${cleanupFails ? "throw new Error('forwarding cleanup unconfirmed')" : 'return undefined'} }
} }`
    writeFileSync(hook, `import { registerHooks } from 'node:module'; registerHooks({ resolve(specifier, context, next) { return specifier.endsWith('/tailscale_serve.mjs') ? { url: ${JSON.stringify('data:text/javascript,' + encodeURIComponent(forwarding))}, shortCircuit: true } : next(specifier, context) } });`)
    const child = spawn(process.execPath, ['--import', hook, script, html, '--tailscale', '--no-open', '--output', output], { stdio: ['ignore', 'pipe', 'pipe'] })
    let stdout = '', stderr = ''
    child.stdout.on('data', chunk => { stdout += chunk })
    child.stderr.on('data', chunk => { stderr += chunk })
    const closed = new Promise(resolve => child.once('close', code => resolve(code)))
    const bound = setTimeout(() => child.kill('SIGKILL'), 10_000)
    let port
    try {
      const deadline = Date.now() + 5000
      while (!port && Date.now() < deadline) {
        try {
          const log = readFileSync(join(directory, 'feedback.log'), 'utf8')
          const ready = log.split('\n').find(line => line.includes('Review server ready'))
          if (ready) port = JSON.parse(ready.slice(ready.indexOf('{'))).port
        } catch (error) { if (error.code !== 'ENOENT') throw error }
        if (!port) await new Promise(resolve => setTimeout(resolve, 10))
      }
      assert.ok(port, 'the foreground CLI must start its real listener')
      if (action !== 'failure') {
        const call = (path, method = 'GET') => new Promise((resolve, reject) => {
          const headers = { host: 'review.fixture:9443', origin: 'https://review.fixture:9443', connection: 'close' }
          const invocation = request({ hostname: '127.0.0.1', port, path, method, headers }, response => {
            let body = ''
            response.setEncoding('utf8')
            response.on('data', chunk => { body += chunk })
            response.on('end', () => resolve({ status: response.statusCode, body }))
          })
          invocation.setTimeout(2000, () => invocation.destroy(new Error('fixture request timed out')))
          invocation.once('error', reject)
          invocation.end(method === 'POST' ? '{}' : undefined)
        })
        const page = await call('/page.html')
        assert.equal(page.status, 200)
        const endpoint = /const endpoint\s*=\s*"([^"]+)"/.exec(page.body)?.[1]
        assert.ok(endpoint)
        const response = await call(`${endpoint}/${action}`, 'POST')
        assert.equal(response.status, 200)
      }
      assert.equal(await closed, expected, stderr)
      const log = readFileSync(join(directory, 'feedback.log'), 'utf8')
      if (cleanupFails) {
        assert.match(log, /ERROR Review cleanup failed/)
        assert.match(log, /"event":"review_cleanup_failed"/)
        assert.match(log, new RegExp(`"review_exit_code":${action === 'submit' ? 0 : expected}`))
        assert.match(log, new RegExp(`"exit_code":${expected}`))
        assert.match(stderr, /forwarding cleanup unconfirmed/)
        if (action === 'submit') {
          assert.match(stderr, /Feedback was saved, but cleanup is incomplete/)
          assert.match(log, /"feedback_saved":true/)
        }
      } else assert.doesNotMatch(log, /review_cleanup_failed/)
      assert.match(log, /Review server stopped/)
      if (action === 'submit') assert.deepEqual(JSON.parse(readFileSync(output, 'utf8')).comments, [])
      if (action === 'failure') assert.match(stderr, /original forwarding failure/)
      await assert.rejects(fetch(`http://127.0.0.1:${port}/page.html`, { signal: AbortSignal.timeout(1000) }))
    } finally {
      clearTimeout(bound)
      if (child.exitCode === null && child.signalCode === null) child.kill('SIGKILL')
      await closed
    }
  }
})
