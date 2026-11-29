import { after, test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import {
  copyFileSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { createServer, get } from "node:https";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { rdsBundlePin, verifyRdsBundle } from "./check-rds-ca.mjs";

const root = resolve(import.meta.dirname, "..");
const digest = (bytes) => createHash("sha256").update(bytes).digest("hex");
const original = readFileSync(join(root, "docker/Dockerfile"), "utf8");
const declared = rdsBundlePin(original);
const directory = mkdtempSync(join(tmpdir(), "mar-rds-ca-test-"));
after(() => rmSync(directory, { recursive: true, force: true }));
const key = join(directory, "key.pem"),
  cert = join(directory, "cert.pem");
const generated = spawnSync(
  "openssl",
  [
    "req",
    "-x509",
    "-newkey",
    "rsa:2048",
    "-nodes",
    "-keyout",
    key,
    "-out",
    cert,
    "-days",
    "1",
    "-subj",
    "/CN=127.0.0.1",
    "-addext",
    "subjectAltName=IP:127.0.0.1",
  ],
  { timeout: 10000, encoding: "utf8" },
);
assert.equal(generated.status, 0, generated.stderr);
const ca = readFileSync(cert);
async function endpoint(t, handler) {
  const requests = [];
  const server = createServer(
    { key: readFileSync(key), cert: ca },
    (req, res) => {
      requests.push({ method: req.method, url: req.url, headers: req.headers });
      handler(req, res, requests.length);
    },
  );
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(async () => {
    server.closeAllConnections();
    await new Promise((resolve) => server.close(resolve));
  });
  const url =
    "https://127.0.0.1:" + server.address().port + "/global-bundle.pem";
  // Only tests redirect the destination and supply their private loopback CA.
  const request = (_url, options, callback) => {
    assert.equal(
      options.agent,
      false,
      "production attempts must avoid the global HTTPS pool",
    );
    return get(url, { ...options, ca }, callback);
  };
  return { requests, options: { request, backoffMs: 1, timeoutMs: 300 } };
}
const pin = (bytes) => ({ ...declared, sha256: digest(bytes) });

test("RDS selector derives the canonical multiline ADD pin and refuses missing, malformed or ambiguous declarations", () => {
  assert.match(declared.sha256, /^[a-f0-9]{64}$/);
  assert.equal(
    declared.url,
    "https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem",
  );
  const add = `ADD --checksum=sha256:${declared.sha256} --chmod=0444 ${declared.url} /etc/ssl/certs/rds-ca-bundle.pem`;
  for (const text of [
    "",
    original.replace(declared.sha256, "f".repeat(63)),
    original.replace("--checksum=sha256:" + declared.sha256, ""),
    original + "\n" + add,
    original.replace("/etc/ssl/certs/rds-ca-bundle.pem", "/wrong.pem"),
    original.replace(declared.url, declared.url + "?alias"),
    original.replace("AS trusted", "AS wrong"),
    original.replace("--chmod=0444", "--chmod=0644"),
  ]) {
    assert.throws(() => rdsBundlePin(text));
  }
  const syntheticSha = "ab".repeat(32);
  const syntheticUrl =
    "https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem";
  const synthetic = `FROM scratch AS trusted
ADD --checksum=sha256:${syntheticSha} --chmod=0444 ${syntheticUrl} /etc/ssl/certs/rds-ca-bundle.pem`;
  assert.deepEqual(rdsBundlePin(synthetic), {
    sha256: syntheticSha,
    url: syntheticUrl,
  });
});

test("RDS selector ignores ENV RUN and cross-stage COPY references while validating only declared ADDs", () => {
  const sha = "cd".repeat(32);
  const url =
    "https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem";
  const add = `ADD --checksum=sha256:${sha} --chmod=0444 ${url} /etc/ssl/certs/rds-ca-bundle.pem`;
  const source = `FROM scratch AS trusted
${add}
ENV PGSSLROOTCERT=/etc/ssl/certs/rds-ca-bundle.pem
RUN test -r /etc/ssl/certs/rds-ca-bundle.pem
FROM scratch AS consumer
COPY --from=trusted /etc/ssl/certs/rds-ca-bundle.pem /bundle.pem`;
  assert.deepEqual(rdsBundlePin(source), { sha256: sha, url });
  for (const invalid of [
    source.replace(add, add.replace(sha, "bad")),
    source.replace(add, add.replace(url, url + "?alias")),
    source.replace(add, add + "\n" + add),
    source.replace("FROM scratch AS trusted", "FROM scratch AS wrong"),
    source + "\n" + add,
  ])
    assert.throws(() => rdsBundlePin(invalid));
});

// Spawn the actual engineering CLI from a small owned source copy. Invalid pins
// fail before HTTPS; controlled request failures use a builtin-only preload.
function cliFixture(dockerfile = "FROM scratch AS trusted\n") {
  const repo = mkdtempSync(join(directory, "cli-"));
  mkdirSync(join(repo, "scripts"));
  mkdirSync(join(repo, "docker"));
  for (const file of ["check-rds-ca.mjs", "dockerfile-instructions.mjs"])
    copyFileSync(join(root, "scripts", file), join(repo, "scripts", file));
  writeFileSync(join(repo, "docker/Dockerfile"), dockerfile);
  return repo;
}

test("real CLI rejects an invalid declaration through direct and absolute symlink paths", () => {
  const repo = cliFixture();
  const direct = join(repo, "scripts/check-rds-ca.mjs");
  const linkedDirectory = repo + "-link";
  const linkedFile = join(repo, "scripts/check-rds-ca-link.mjs");
  symlinkSync(repo, linkedDirectory, "dir");
  symlinkSync(direct, linkedFile, "file");
  for (const flags of [
    [],
    ["--preserve-symlinks-main"],
    ["--preserve-symlinks", "--preserve-symlinks-main"],
  ]) {
    for (const entry of [
      direct,
      join(linkedDirectory, "scripts/check-rds-ca.mjs"),
      linkedFile,
    ]) {
      const result = spawnSync(process.execPath, [...flags, entry], {
        cwd: repo,
        env: process.env,
        encoding: "utf8",
        timeout: 10000,
      });
      assert.equal(
        result.status,
        1,
        JSON.stringify({ flags, entry, stderr: result.stderr }),
      );
      assert.equal(result.stdout, "");
      assert.match(
        result.stderr,
        /Expected exactly one checksum-pinned official RDS global bundle ADD/,
      );
    }
  }
});

test("CLI diagnostic reports aggregate connection causes and a nonempty fallback after bounded retries", () => {
  const sha = "ab".repeat(32);
  const repo = cliFixture(`FROM scratch AS trusted
ADD --checksum=sha256:${sha} --chmod=0444 https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem /etc/ssl/certs/rds-ca-bundle.pem`);
  for (const detailed of [true, false]) {
    const attempts = join(repo, "attempts-" + detailed);
    const preload = join(repo, "network-" + detailed + ".cjs");
    writeFileSync(
      preload,
      `const https = require('node:https');
const {EventEmitter} = require('node:events');
const {appendFileSync} = require('node:fs');
https.get = () => {
  appendFileSync(${JSON.stringify(attempts)}, 'attempt\\n');
  const request = new EventEmitter(); request.destroy = () => {};
  process.nextTick(() => request.emit('error', new AggregateError(${detailed ? "[new Error('connect ECONNREFUSED synthetic-address-one'), new Error('connect ECONNREFUSED synthetic-address-two')]" : "[]"}, '')));
  return request;
};
require('node:module').syncBuiltinESMExports();
`,
    );
    const result = spawnSync(
      process.execPath,
      ["--require", preload, join(repo, "scripts/check-rds-ca.mjs")],
      {
        cwd: repo,
        env: process.env,
        encoding: "utf8",
        timeout: 10000,
      },
    );
    assert.equal(result.status, 1, result.stderr);
    assert.equal(result.stdout, "");
    assert.ok(
      result.stderr.trim(),
      "CLI must never emit only a blank diagnostic",
    );
    if (detailed) {
      assert.match(result.stderr, /connect ECONNREFUSED synthetic-address-one/);
      assert.match(result.stderr, /connect ECONNREFUSED synthetic-address-two/);
    } else assert.match(result.stderr, /AggregateError/);
    assert.equal(readFileSync(attempts, "utf8").trim().split("\n").length, 3);
  }
});

test("fresh TLS GET observes changed bytes at the same URL after success; mismatch is permanent", async (t) => {
  let body = "synthetic A";
  const f = await endpoint(t, (_req, res) => res.end(body));
  const expected = pin(body);
  assert.equal((await verifyRdsBundle(expected, f.options)).bytes, body.length);
  body = "synthetic B";
  await assert.rejects(verifyRdsBundle(expected, f.options), (error) =>
    error.message.includes(
      "expected " + expected.sha256 + ", actual " + digest(body),
    ),
  );
  assert.equal(
    f.requests.length,
    2,
    "second invocation must contact the server again, without retrying mismatch",
  );
  for (const req of f.requests) {
    assert.equal(req.method, "GET");
    assert.equal(req.headers["accept-encoding"], "identity");
    assert.equal(req.headers["if-none-match"], undefined);
    assert.equal(req.headers["if-modified-since"], undefined);
  }
});

test("explicit identity encoding accepts raw matching bytes case-insensitively and still rejects mismatch", async (t) => {
  for (const encoding of ["identity", "IdEnTiTy"]) {
    const f = await endpoint(t, (_req, res) => {
      res.setHeader("Content-Encoding", encoding);
      res.end("valid identity bytes");
    });
    const expected = pin("valid identity bytes");
    const result = await verifyRdsBundle(expected, f.options);
    assert.equal(result.sha256, expected.sha256);
    assert.equal(result.attempts, 1);
    await assert.rejects(
      verifyRdsBundle(pin("other bytes"), f.options),
      /SHA256 mismatch/,
    );
    assert.equal(f.requests.length, 2, "identity mismatch remains permanent");
  }
});

test("transient HTTP and dropped transport retry, then return the exact fresh hash", async (t) => {
  for (const status of [408, 429, 500, 503, "drop"]) {
    const f = await endpoint(t, (_req, res, n) => {
      if (n === 1) {
        if (status === "drop") res.destroy();
        else {
          res.writeHead(status);
          res.end();
        }
      } else res.end("valid");
    });
    const result = await verifyRdsBundle(pin("valid"), f.options);
    assert.equal(result.attempts, 2);
    assert.equal(f.requests.length, 2);
    assert.equal(result.sha256, digest("valid"));
  }
});

test("503 exhaustion stops after three attempts; permission errors never retry", async (t) => {
  for (const [status, count] of [
    [503, 3],
    [403, 1],
  ]) {
    const f = await endpoint(t, (_req, res) => {
      res.writeHead(status);
      res.end();
    });
    await assert.rejects(
      verifyRdsBundle(pin("valid"), f.options),
      new RegExp("HTTP " + status),
    );
    assert.equal(f.requests.length, count);
  }
});

test("redirects, encoding and byte limits fail permanently without following or stale fallback", async (t) => {
  for (const mode of ["redirect", "encoding", "length", "stream"]) {
    const f = await endpoint(t, (_req, res) => {
      if (mode === "redirect") res.writeHead(302, { Location: declared.url });
      if (mode === "encoding") res.setHeader("Content-Encoding", "gzip");
      if (mode === "length") res.setHeader("Content-Length", "100");
      if (mode === "stream") res.write("too");
      res.end("large");
    });
    await assert.rejects(
      verifyRdsBundle(pin("valid"), { ...f.options, maxBytes: 5 }),
      /HTTP 302|encoding or size|byte limit/,
    );
    assert.equal(f.requests.length, 1);
  }
});

test("timeouts and truncated transport have bounded three-attempt exhaustion", async (t) => {
  for (const mode of ["timeout", "truncated"]) {
    const f = await endpoint(t, (_req, res) => {
      if (mode === "truncated") {
        res.writeHead(200, { "Content-Length": "100" });
        res.write("short");
        setTimeout(() => res.destroy(), 5);
      }
    });
    await assert.rejects(
      verifyRdsBundle(pin("valid"), { ...f.options, timeoutMs: 40 }),
    );
    assert.equal(f.requests.length, 3);
  }
});
