import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { fileURLToPath, pathToFileURL } from "node:url";
import { test } from "node:test";

const artifactRoot = fileURLToPath(
  new URL("../../.agent-layer/tmp/", import.meta.url),
);
mkdirSync(artifactRoot, { recursive: true });
const script = fileURLToPath(
  new URL("../scripts/runtime-env.mjs", import.meta.url),
);
const nextEnv = createRequire(
  createRequire(import.meta.url).resolve("next/package.json"),
).resolve("@next/env");
const releases = new URL("../app/api/releases/route.ts", import.meta.url).href;
const config = {
  NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_public_example",
  MAR_AWS_REGION: "us-east-1",
  MAR_CLERK_SECRET_PARAMETER: "/mar/website/clerk-secret-key",
  MAR_CONTACT_RATE_LIMIT_TABLE: "website-contact",
  MAR_ACCOUNT_TABLE: "website-accounts",
  MAR_LICENSE_DELIVERY_KEY: "arn:aws:kms:us-east-1:123456789012:key/example",
  MAR_CONTACT_FROM: "no-reply@example.com",
  MAR_CONTACT_TO: "contact@example.com",
};

function run(overrides: Record<string, string | undefined> = {}) {
  const directory = mkdtempSync(artifactRoot + "website-runtime-env-");
  const result = spawnSync(process.execPath, [script], {
    cwd: directory,
    encoding: "utf8",
    env: { NODE_ENV: "production", ...config, ...overrides },
    timeout: 10000,
  });
  return { directory, result };
}

function load(directory: string) {
  // A fresh server process must read the generated file, without the build
  // process's original config masking serialization failures or expansion.
  const result = spawnSync(
    process.execPath,
    [
      "--experimental-strip-types",
      "--input-type=module",
      "--eval",
      `import nextEnv from ${JSON.stringify(pathToFileURL(nextEnv).href)};
       const { parsedEnv } = nextEnv.loadEnvConfig(process.cwd());
       const { GET } = await import(${JSON.stringify(releases)});
       const response = await GET();
       console.log(JSON.stringify({ config: parsedEnv, status: response.status,
         cacheControl: response.headers.get("cache-control"), body: await response.json() }));`,
    ],
    {
      cwd: directory,
      encoding: "utf8",
      env: { NODE_ENV: "production" },
      timeout: 10000,
    },
  );
  assert.equal(result.status, 0, result.stderr);
  return JSON.parse(result.stdout);
}

test("Amplify's runtime config contains only approved non-secret values", () => {
  const { directory, result } = run({
    MAR_WEBSITE_COMING_SOON: "true",
    MAR_GITHUB_OAUTH_CLIENT_ID: "Ov23li0TX4SVLsZcnvo7",
    MAR_GITHUB_OAUTH_SECRET_PARAMETER: "/test/server-profile-secret",
    MAR_GITHUB_OAUTH_SECRET:
      "synthetic-github-secret-must-not-enter-the-bundle",
    CLERK_SECRET_KEY: "synthetic-secret-must-not-enter-the-bundle",
    AWS_SECRET_ACCESS_KEY: "synthetic-aws-secret-must-not-enter-the-bundle",
    NEXT_PUBLIC_UNRELATED_VALUE: "unexpected-variable",
  });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(load(directory).config, {
    ...config,
    MAR_WEBSITE_COMING_SOON: "true",
    MAR_GITHUB_OAUTH_CLIENT_ID: "Ov23li0TX4SVLsZcnvo7",
    MAR_GITHUB_OAUTH_SECRET_PARAMETER: "/test/server-profile-secret",
  });
  assert.doesNotMatch(
    readFileSync(directory + "/.env.production", "utf8"),
    /synthetic-|SECRET_ACCESS_KEY|CLERK_SECRET_KEY|UNRELATED/,
  );
  assert.equal(result.stdout, "");
});

test("coming-soon configuration accepts explicit launch and rejects invalid flags", () => {
  const launch = run({ MAR_WEBSITE_COMING_SOON: "false" });
  assert.equal(launch.result.status, 0, launch.result.stderr);
  assert.equal(load(launch.directory).config.MAR_WEBSITE_COMING_SOON, "false");
  const invalid = run({ MAR_WEBSITE_COMING_SOON: "off" });
  assert.notEqual(invalid.result.status, 0);
  assert.match(
    invalid.result.stderr,
    /Invalid Amplify configuration: MAR_WEBSITE_COMING_SOON/,
  );
  assert.equal(existsSync(invalid.directory + "/.env.production"), false);
});

test("Amplify rejects missing required configuration before writing its env file", () => {
  const { directory, result } = run({ MAR_CLERK_SECRET_PARAMETER: undefined });
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr,
    /Missing or invalid Amplify configuration: MAR_CLERK_SECRET_PARAMETER/,
  );
  assert.equal(existsSync(directory + "/.env.production"), false);
});

test("configuration cannot inject additional environment entries", () => {
  for (const name of ["MAR_CONTACT_TO", "NEXT_PUBLIC_CLERK_SIGN_IN_URL"]) {
    for (const control of ["\n", "\r"]) {
      const { directory, result } = run({
        [name]: `invalid${control}INJECTED=value`,
      });
      assert.notEqual(result.status, 0);
      assert.equal(existsSync(directory + "/.env.production"), false);
      assert.doesNotMatch(result.stderr, /INJECTED/);
    }
  }
});

test("published catalog survives the production Next loader and releases route", () => {
  const bundle = "b".repeat(64);
  const sha256 = "a".repeat(64);
  const artifact = (file: string) => ({
    url: `https://dfixture.cloudfront.net/releases/v1.2.3/${bundle}/${sha256}/${file}`,
    sha256,
    bytes: 1,
  });
  const catalog = {
    protocol: "mar-lifecycle/1",
    entries: [
      {
        version: "v1.2.3",
        bundle_id: bundle,
        release: artifact("release.json"),
        worker: artifact("worker"),
        sidecar: artifact("compatibility.json"),
        withdrawn: false,
      },
    ],
  };
  const raw = JSON.stringify(catalog);
  const { directory, result } = run({ MAR_UPGRADE_CATALOG: raw });
  assert.equal(result.status, 0, result.stderr);
  const loaded = load(directory);
  assert.equal(loaded.status, 200);
  assert.equal(loaded.cacheControl, "no-store");
  assert.deepEqual(loaded.body, catalog);
  assert.deepEqual(loaded.config, { ...config, MAR_UPGRADE_CATALOG: raw });
});

test("ordinary configuration preserves quotes, hashes, dollars and literal backslash escapes through Next", () => {
  for (const value of [
    ' /sign-in?label="Owner\'s"&next=$MAR_AWS_REGION#continue ',
    "/sign-in?label=`code`#path\\n\\r\\t\\\\end",
    "/sign-in?next=C:\\new\\release\\index",
    "/sign-in?label=Owner's `code`#continue",
    "/sign-in?next=$MAR_AWS_REGION&literal=${MAR_AWS_REGION}&escaped=\\$MAR_AWS_REGION&dollars=$$",
  ]) {
    const overrides = {
      NEXT_PUBLIC_CLERK_SIGN_IN_URL: value,
      NEXT_PUBLIC_CLERK_SIGN_UP_URL: "/sign-up",
    };
    const { directory, result } = run(overrides);
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(load(directory).config, {
      ...config,
      ...overrides,
    });
  }
});

test("trailing backslashes fail before swallowing later required or optional entries", () => {
  for (const [name, next] of [
    ["MAR_CONTACT_FROM", "MAR_CONTACT_TO"],
    ["NEXT_PUBLIC_CLERK_SIGN_IN_URL", "NEXT_PUBLIC_CLERK_SIGN_UP_URL"],
  ]) {
    const overrides = {
      [name]: "private-trailing-marker\\path",
      [next]: "x' #private-next-marker",
    };
    const safe = run(overrides);
    assert.equal(safe.result.status, 0, safe.result.stderr);
    assert.deepEqual(load(safe.directory).config, { ...config, ...overrides });

    const { directory, result } = run({
      ...overrides,
      [name]: "private-trailing-marker\\",
    });
    assert.notEqual(result.status, 0);
    assert.match(
      result.stderr,
      new RegExp(`configuration: ${name} must not end in a backslash`),
    );
    assert.doesNotMatch(
      result.stderr,
      /private-trailing-marker|private-next-marker/,
    );
    assert.equal(result.stdout, "");
    assert.equal(existsSync(directory + "/.env.production"), false);
  }
});

test("unsupported dotenv combinations fail before writing without exposing values", () => {
  for (const name of ["MAR_CONTACT_FROM", "NEXT_PUBLIC_CLERK_SIGN_IN_URL"]) {
    for (const value of [
      "private-marker 'single' \"double\" `backtick` #end",
      "private-marker 'single' `backtick` #literal\\n",
    ]) {
      const { directory, result } = run({ [name]: value });
      assert.notEqual(result.status, 0);
      assert.match(
        result.stderr,
        new RegExp(`configuration: ${name} cannot be safely represented`),
      );
      assert.doesNotMatch(result.stderr, /private-marker/);
      assert.equal(existsSync(directory + "/.env.production"), false);
      assert.equal(result.stdout, "");
    }
  }
});
