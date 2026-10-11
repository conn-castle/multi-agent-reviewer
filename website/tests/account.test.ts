import assert from "node:assert/strict";
import { test } from "node:test";
import { handleAccount, publicGitHubAccount } from "../lib/account-http.ts";
import {
  AccountError,
  accountConflict,
  type AccountRecord,
  type AccountStore,
  type AccountUse,
  type GitHubAccount,
} from "../lib/account.ts";

const alice: GitHubAccount = {
  id: 101,
  login: "alice",
  name: "Alice",
  email: null,
};
function fixture() {
  const records = new Map<
    string,
    { account: AccountRecord; github: GitHubAccount[] }
  >();
  let owner: string | null = "owner-a";
  let lookups = 0;
  let profile = alice;
  const store: AccountStore = {
    async workspace(owner) {
      let record = records.get(owner);
      if (!record) {
        record = {
          account: {
            id: crypto.randomUUID(),
            owner,
            revision: 0,
            use: null,
            createdAt: "2026-10-09T00:00:00Z",
          },
          github: [],
        };
        records.set(owner, record);
      }
      return structuredClone(record);
    },
    async changeUse(account, use) {
      update(account).account.use = use;
    },
    async add(account, profile) {
      update(account).github.push(profile);
    },
    async remove(account, id) {
      const record = update(account);
      record.github = record.github.filter((item) => item.id !== id);
    },
    async limitLookup() {},
  };
  function update(account: AccountRecord) {
    const current = records.get(account.owner)!;
    if (current.account.revision !== account.revision) accountConflict();
    current.account.revision++;
    return current;
  }
  const deps = {
    owner: async () => owner,
    store: () => store,
    lookup: async () => {
      lookups++;
      return structuredClone(profile);
    },
  };
  const call = (path = "", value?: unknown, headers?: Record<string, string>) =>
    handleAccount(
      new Request(`https://multiagentreviewer.com/api/account${path}`, {
        ...(value === undefined
          ? {}
          : { method: "POST", body: JSON.stringify(value) }),
        headers: {
          origin: "https://multiagentreviewer.com",
          "content-type": "application/json",
          ...headers,
        },
      }),
      deps,
    );
  return {
    call,
    records,
    deps,
    setOwner(value: string | null) {
      owner = value;
    },
    setProfile(value: GitHubAccount) {
      profile = value;
    },
    lookups: () => lookups,
  };
}

test("website accounts are private, owner-bound, and navigation never declares use or starts a trial", async () => {
  const f = fixture();
  f.setOwner(null);
  assert.equal((await f.call()).status, 401);
  assert.equal(f.records.size, 0);
  f.setOwner("owner-a");
  const response = await f.call();
  assert.equal(response.headers.get("cache-control"), "private, no-store");
  const first = await response.json();
  assert.equal(first.account.use, null);
  assert.equal(first.account.trialStartedAt, undefined);
  assert.equal((await (await f.call()).json()).account.id, first.account.id);
  f.setOwner("owner-b");
  const second = await (await f.call()).json();
  assert.notEqual(first.account.id, second.account.id);
  assert.equal(
    (
      await f.call("/use", {
        account_id: first.account.id,
        revision: 0,
        use: "commercial",
        confirmed: true,
      })
    ).status,
    400,
  );
  assert.equal(f.records.get("owner-a")!.account.use, null);
});

test("declarations require explicit confirmation and cross-site requests cannot mutate the account", async () => {
  const f = fixture();
  assert.equal(
    (
      await f.call("/use", {
        revision: 0,
        use: "noncommercial",
        confirmed: false,
      })
    ).status,
    400,
  );
  assert.equal(
    (
      await f.call(
        "/use",
        { revision: 0, use: "commercial", confirmed: true },
        { origin: "https://attacker.example" },
      )
    ).status,
    403,
  );
  assert.equal(
    (await f.call("/use", { revision: 0, use: "commercial", confirmed: true }))
      .status,
    200,
  );
  assert.equal(f.records.get("owner-a")!.account.use, "commercial");
  assert.equal(
    (
      await f.call("/use", {
        revision: 1,
        use: "noncommercial",
        confirmed: true,
      })
    ).status,
    200,
  );
  assert.equal(f.records.get("owner-a")!.account.use, "noncommercial");
});

test("account mutations support the actual local and hosted origin while rejecting foreign origins", async () => {
  for (const origin of [
    "http://localhost:3000",
    "https://branch-preview.amplifyapp.com",
  ]) {
    const f = fixture();
    f.setOwner("owner-a");
    const request = (source: string) =>
      new Request(`${origin}/api/account/use`, {
        method: "POST",
        headers: { origin: source, "content-type": "application/json" },
        body: JSON.stringify({
          use: "commercial",
          confirmed: true,
          revision: 0,
        }),
      });
    assert.equal(
      (await handleAccount(request("https://attacker.example"), f.deps)).status,
      403,
    );
    assert.equal(f.records.size, 0);
    assert.equal((await handleAccount(request(origin), f.deps)).status, 200);
    assert.equal(f.records.get("owner-a")?.account.use, "commercial");
  }
});

test("public GitHub identities are rechecked before saving; missing emails and renames do not create duplicate seats", async () => {
  const f = fixture();
  await f.call("/use", { revision: 0, use: "commercial", confirmed: true });
  assert.deepEqual(
    await (await f.call("/github/lookup", { login: "@alice" })).json(),
    { profile: alice },
  );
  assert.equal(
    (await f.call("/github/add", { revision: 1, login: "alice", id: 999 }))
      .status,
    409,
  );
  assert.equal(f.records.get("owner-a")!.github.length, 0);
  assert.equal(
    (
      await f.call("/github/add", {
        revision: 1,
        login: "alice",
        id: 101,
        name: "forged",
      })
    ).status,
    400,
  );
  const added = await (
    await f.call("/github/add", { revision: 1, login: "alice", id: 101 })
  ).json();
  assert.deepEqual(added.github, [alice]);
  f.setProfile({ ...alice, login: "alice-renamed" });
  const duplicate = await (
    await f.call("/github/add", {
      revision: 2,
      login: "alice-renamed",
      id: 101,
    })
  ).json();
  assert.equal(duplicate.github.length, 1);
  assert.equal(duplicate.account.revision, 2);
  await f.call("/use", { revision: 2, use: "noncommercial", confirmed: true });
  assert.deepEqual(f.records.get("owner-a")!.github, [alice]);
  assert.equal(
    (
      await f.call("/github/add", {
        revision: 3,
        login: "alice-renamed",
        id: 101,
      })
    ).status,
    409,
  );
  assert.equal(
    (await f.call("/github/remove", { revision: 3, id: 101 })).status,
    200,
  );
  assert.deepEqual(f.records.get("owner-a")!.github, []);
});

test("simultaneous stale edits produce a conflict and preserve the winning declaration", async () => {
  const f = fixture();
  const responses = await Promise.all([
    f.call("/use", { revision: 0, use: "commercial", confirmed: true }),
    f.call("/use", { revision: 0, use: "noncommercial", confirmed: true }),
  ]);
  assert.deepEqual(
    responses.map((response) => response.status).sort(),
    [200, 409],
  );
  assert.equal(f.records.get("owner-a")!.account.revision, 1);
});

test("invalid fields, oversized bodies and unsupported routes fail before external profile lookup", async () => {
  const f = fixture();
  for (const login of [
    "https://github.com/alice",
    "../../alice",
    "@",
    "-alice",
    "alice-",
  ]) {
    assert.equal((await f.call("/github/lookup", { login })).status, 400);
  }
  assert.equal(
    (await f.call("/github/lookup", { login: "a".repeat(5000) })).status,
    413,
  );
  assert.equal((await f.call("/unknown", {})).status, 404);
  assert.equal((await f.call("/use")).status, 405);
  assert.equal(f.lookups(), 0);
});

test("storage and GitHub failures remain actionable without leaking upstream secrets or declaring success", async (context) => {
  const f = fixture();
  const logs: string[] = [];
  context.mock.method(console, "error", (value: unknown) =>
    logs.push(String(value)),
  );
  f.deps.lookup = async () => {
    throw new Error("synthetic-secret-upstream-body");
  };
  const response = await f.call("/github/lookup", { login: "alice" });
  assert.equal(response.status, 503);
  assert.match((await response.json()).message, /couldn't confirm/);
  assert.doesNotMatch(logs.join("\n"), /synthetic-secret|alice|owner-a/);
  assert.match(logs[0], /github_lookup/);
  assert.equal(f.records.size, 0);
  f.deps.store = () => {
    throw new Error("synthetic-private-configuration");
  };
  assert.equal((await f.call()).status, 503);
  assert.match(logs[1], /storage/);
});

test("upstream lookup rejects organizations, rate limits and malformed identity; uses only public profile fields", async (context) => {
  let response = Response.json({
    ...alice,
    type: "User",
    private_email: "not-for-us@example.com",
  });
  context.mock.method(
    globalThis,
    "fetch",
    async (url: unknown, options: RequestInit) => {
      assert.equal(url, "https://api.github.com/users/alice");
      assert.equal(options.redirect, "error");
      assert.equal(options.cache, "no-store");
      assert.equal(new Headers(options.headers).has("authorization"), false);
      return response;
    },
  );
  assert.deepEqual(await publicGitHubAccount("alice"), alice);
  response = Response.json({ id: 101, login: "alice", type: "Organization" });
  await assert.rejects(
    publicGitHubAccount("alice"),
    (error: unknown) =>
      error instanceof AccountError && error.code === "github_organization",
  );
  response = Response.json(
    {},
    { status: 403, headers: { "x-ratelimit-remaining": "0" } },
  );
  await assert.rejects(
    publicGitHubAccount("alice"),
    (error: unknown) => error instanceof AccountError && error.status === 429,
  );
  response = Response.json({ id: "101", login: "alice", type: "User" });
  await assert.rejects(publicGitHubAccount("alice"), /invalid public profile/);
});
