import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { test } from "node:test";

const artifactRoot = fileURLToPath(
  new URL("../../.agent-layer/tmp/", import.meta.url),
);
mkdirSync(artifactRoot, { recursive: true });
const script = fileURLToPath(
  new URL("../scripts/runtime-env.mjs", import.meta.url),
);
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
    env: { ...process.env, ...config, ...overrides },
  });
  return { directory, result };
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
  const text = readFileSync(directory + "/.env.production", "utf8");
  assert.match(
    text,
    /MAR_CLERK_SECRET_PARAMETER="\/mar\/website\/clerk-secret-key"/,
  );
  assert.doesNotMatch(
    text,
    /synthetic-|SECRET_ACCESS_KEY|CLERK_SECRET_KEY|UNRELATED/,
  );
  assert.match(text, /MAR_GITHUB_OAUTH_CLIENT_ID="Ov23li0TX4SVLsZcnvo7"/);
  assert.match(
    text,
    /MAR_GITHUB_OAUTH_SECRET_PARAMETER="\/test\/server-profile-secret"/,
  );
  assert.equal(result.stdout, "");
  assert.match(text, /MAR_WEBSITE_COMING_SOON="true"/);
});

test("coming-soon configuration accepts explicit launch and rejects invalid flags", () => {
  const launch = run({ MAR_WEBSITE_COMING_SOON: "false" });
  assert.equal(launch.result.status, 0, launch.result.stderr);
  assert.match(
    readFileSync(launch.directory + "/.env.production", "utf8"),
    /MAR_WEBSITE_COMING_SOON="false"/,
  );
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
  for (const overrides of [
    { MAR_CONTACT_TO: "contact@example.com\nINJECTED=value" },
    { NEXT_PUBLIC_CLERK_SIGN_IN_URL: "/sign-in\nINJECTED=value" },
  ]) {
    const { directory, result } = run(overrides);
    assert.notEqual(result.status, 0);
    assert.equal(existsSync(directory + "/.env.production"), false);
    assert.doesNotMatch(result.stderr, /INJECTED/);
  }
});
