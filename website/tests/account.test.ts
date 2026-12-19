const profileTransport = {
  credentials: async () => ({ client: "app", secret: "synthetic" }),
  fetch: (...args: Parameters<typeof fetch>) => fetch(...args),
  now: Date.now,
};
import assert from "node:assert/strict";
import { test } from "node:test";
import { handleAccount, publicGitHubAccount } from "../lib/account-http.ts";
import {
  AccountError,
  accountConflict,
  type AccountRecord,
  type AccountStore,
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
            createdAt: "2026-10-09T00:00:00Z",
          },
          github: [],
        };
        records.set(owner, record);
      }
      return structuredClone(record);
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

test("website accounts are private and navigation never declares installation use or starts a trial", async () => {
  const f = fixture();
  f.setOwner(null);
  const unauthenticated = await f.call();
  assert.equal(unauthenticated.status, 401);
  const unauthenticatedBody = await unauthenticated.json();
  assert.equal(unauthenticatedBody.error, "sign_in_required");
  assert.match(unauthenticatedBody.request_id, /^[0-9a-f-]{36}$/);
  assert.equal("code" in unauthenticatedBody, false);
  assert.equal("requestId" in unauthenticatedBody, false);
  assert.equal(f.records.size, 0);
  f.setOwner("owner-a");
  const response = await f.call();
  assert.equal(response.headers.get("cache-control"), "private, no-store");
  const first = await response.json();
  assert.equal(first.account.use, undefined);
  assert.equal(first.account.trialStartedAt, undefined);
  assert.equal((await (await f.call()).json()).account.id, first.account.id);
  f.setOwner("owner-b");
  assert.notEqual((await (await f.call()).json()).account.id, first.account.id);
  assert.equal(
    (await f.call("/use", { revision: 0, use: "commercial", confirmed: true }))
      .status,
    404,
  );
  assert.equal("use" in f.records.get("owner-a")!.account, false);
});
test("account seat mutations enforce same-origin without requiring an account-wide declaration", async () => {
  for (const origin of [
    "http://localhost:3000",
    "https://branch-preview.amplifyapp.com",
  ]) {
    const f = fixture();
    const request = (source: string) =>
      new Request(`${origin}/api/account/github/add`, {
        method: "POST",
        headers: { origin: source, "content-type": "application/json" },
        body: JSON.stringify({ revision: 0, login: "alice", id: 101 }),
      });
    assert.equal(
      (await handleAccount(request("https://attacker.example"), f.deps)).status,
      403,
    );
    assert.equal(f.records.size, 0);
    assert.equal((await handleAccount(request(origin), f.deps)).status, 200);
    assert.deepEqual(f.records.get("owner-a")!.github, [alice]);
  }
});
test("public GitHub identities are rechecked before saving; missing emails and renames do not create duplicate seats", async () => {
  const f = fixture();
  assert.deepEqual(
    await (await f.call("/github/lookup", { login: "@alice" })).json(),
    { profile: alice },
  );
  assert.equal(
    (await f.call("/github/add", { revision: 0, login: "alice", id: 999 }))
      .status,
    409,
  );
  assert.equal(
    (
      await f.call("/github/add", {
        revision: 0,
        login: "alice",
        id: 101,
        name: "forged",
      })
    ).status,
    400,
  );
  const added = await (
    await f.call("/github/add", { revision: 0, login: "alice", id: 101 })
  ).json();
  assert.deepEqual(added.github, [alice]);
  f.setProfile({ ...alice, login: "alice-renamed" });
  const duplicate = await (
    await f.call("/github/add", {
      revision: 1,
      login: "alice-renamed",
      id: 101,
    })
  ).json();
  assert.equal(duplicate.github.length, 1);
  assert.equal(duplicate.account.revision, 1);
  assert.equal(
    (await f.call("/github/remove", { revision: 0, id: 101 })).status,
    409,
  );
  assert.equal(
    (await f.call("/github/remove", { revision: 1, id: 101 })).status,
    200,
  );
  assert.deepEqual(f.records.get("owner-a")!.github, []);
});
test("simultaneous stale seat edits conflict without overwriting the winner", async () => {
  const f = fixture();
  const responses = await Promise.all([
    f.call("/github/add", { revision: 0, login: "alice", id: 101 }),
    f.call("/github/add", { revision: 0, login: "alice", id: 101 }),
  ]);
  assert.deepEqual(responses.map((r) => r.status).sort(), [200, 409]);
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
  assert.equal((await f.call("/github/add")).status, 405);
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
  const unavailable = await response.json();
  assert.equal(unavailable.error, "account_unavailable");
  assert.match(unavailable.request_id, /^[0-9a-f-]{36}$/);
  assert.equal("code" in unavailable, false);
  assert.equal("requestId" in unavailable, false);
  assert.match(unavailable.message, /couldn't confirm/);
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
      assert.equal(
        new Headers(options.headers).get("authorization"),
        "Basic " + Buffer.from("app:synthetic").toString("base64"),
      );
      return response;
    },
  );
  assert.deepEqual(
    await publicGitHubAccount("alice", false, profileTransport),
    alice,
  );
  response = Response.json({ id: 101, login: "alice", type: "Organization" });
  await assert.rejects(
    publicGitHubAccount("alice", false, profileTransport),
    (error: unknown) =>
      error instanceof AccountError && error.code === "github_organization",
  );
  response = Response.json(
    {},
    { status: 403, headers: { "x-ratelimit-remaining": "0" } },
  );
  await assert.rejects(
    publicGitHubAccount("alice", false, profileTransport),
    (error: unknown) => error instanceof AccountError && error.status === 429,
  );
  response = Response.json({ id: "101", login: "alice", type: "User" });
  await assert.rejects(
    publicGitHubAccount("alice", false, profileTransport),
    /invalid public profile/,
  );
});

test("administrator lookup rejects bots and organizations as permanent input errors while licensed bots remain valid", async (context) => {
  let type = "Bot";
  context.mock.method(globalThis, "fetch", async () =>
    Response.json({ ...alice, type }),
  );
  await assert.rejects(
    publicGitHubAccount("alice", true, profileTransport),
    (error: unknown) =>
      error instanceof AccountError &&
      error.status === 400 &&
      error.code === "github_bot" &&
      /user account/.test(error.message),
  );
  assert.deepEqual(
    await publicGitHubAccount("alice", false, profileTransport),
    alice,
  );
  type = "Organization";
  await assert.rejects(
    publicGitHubAccount("alice", true, profileTransport),
    (error: unknown) =>
      error instanceof AccountError &&
      error.status === 400 &&
      /user account/.test(error.message) &&
      !/or bot/.test(error.message),
  );
  await assert.rejects(
    publicGitHubAccount("alice", false, profileTransport),
    (error: unknown) =>
      error instanceof AccountError && /user or bot/.test(error.message),
  );
  type = "User";
  assert.deepEqual(
    await publicGitHubAccount("alice", true, profileTransport),
    alice,
  );
});

test("POST /api/account/delete enforces auth, origin, confirmation, revision, and beforeDelete ordering", async () => {
  const f = fixture();
  const deletedOwners: string[] = [];
  let deleteImpl: AccountStore["deleteAccount"] = async (
    account,
    beforeDelete,
  ) => {
    await beforeDelete?.();
    f.records.delete(account.owner);
  };
  let deleteOwnerImpl: ((owner: string) => Promise<void>) | undefined = async (
    owner,
  ) => {
    deletedOwners.push(owner);
  };
  const storeWithDelete: AccountStore = {
    ...f.deps.store(),
    deleteAccount: (account, beforeDelete, now) =>
      deleteImpl!(account, beforeDelete, now),
  };
  const deps = {
    ...f.deps,
    store: () => storeWithDelete,
    get deleteOwner() {
      return deleteOwnerImpl;
    },
  };
  const callDelete = (
    body?: unknown,
    origin = "https://multiagentreviewer.com",
    method = body === undefined ? "GET" : "POST",
  ) =>
    handleAccount(
      new Request("https://multiagentreviewer.com/api/account/delete", {
        method,
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
        headers: {
          origin,
          "content-type": "application/json",
        },
      }),
      deps,
    );

  f.setOwner(null);
  assert.equal(
    (await callDelete({ revision: 0, confirmed: true })).status,
    401,
  );
  f.setOwner("owner-a");
  assert.equal((await callDelete()).status, 405);
  assert.equal(
    (
      await callDelete(
        { revision: 0, confirmed: true },
        "https://attacker.example",
      )
    ).status,
    403,
  );
  assert.equal(
    (await callDelete({ revision: 0, confirmed: false })).status,
    400,
  );
  assert.equal(
    (await callDelete({ revision: 0, confirmed: true, extra: 1 })).status,
    400,
  );
  await f.call("/github/add", { revision: 0, login: "alice", id: 101 });
  assert.equal(
    (await callDelete({ revision: 0, confirmed: true })).status,
    409,
  );

  deleteOwnerImpl = async () => {
    throw new Error("Clerk unavailable");
  };
  assert.equal(
    (await callDelete({ revision: 1, confirmed: true })).status,
    503,
  );
  assert.equal(f.records.has("owner-a"), true);

  deleteOwnerImpl = undefined;
  assert.equal(
    (await callDelete({ revision: 1, confirmed: true })).status,
    503,
  );
  assert.equal(f.records.has("owner-a"), true);

  deleteOwnerImpl = async (owner) => {
    deletedOwners.push(owner);
  };
  const ok = await callDelete({ revision: 1, confirmed: true });
  assert.equal(ok.status, 200);
  assert.deepEqual(await ok.json(), { deleted: true });
  assert.deepEqual(deletedOwners, ["owner-a"]);
  assert.equal(f.records.has("owner-a"), false);
});

test("POST /api/account/github/{add,remove} rejects with 409 subscription_active when subscribed without calling lookup", async () => {
  const f = fixture();
  let subscribed = false;
  const deps = {
    ...f.deps,
    hasActiveSubscription: async () => subscribed,
  };
  const callWithBilling = (path: string, value: unknown) =>
    handleAccount(
      new Request(`https://multiagentreviewer.com/api/account${path}`, {
        method: "POST",
        headers: {
          origin: "https://multiagentreviewer.com",
          "content-type": "application/json",
        },
        body: JSON.stringify(value),
      }),
      deps,
    );

  // When not subscribed, add works.
  const okAdd = await callWithBilling("/github/add", {
    revision: 0,
    login: "alice",
    id: 101,
  });
  assert.equal(okAdd.status, 200);
  assert.equal(f.lookups(), 1);

  // When subscribed, add and remove fail fast with 409 subscription_active and never invoke lookup.
  subscribed = true;
  const gatedAdd = await callWithBilling("/github/add", {
    revision: 1,
    login: "alice",
    id: 101,
  });
  assert.equal(gatedAdd.status, 409);
  const gatedAddBody = await gatedAdd.json();
  assert.equal(gatedAddBody.error, "subscription_active");
  assert.match(gatedAddBody.request_id, /^[0-9a-f-]{36}$/);
  assert.equal(f.lookups(), 1);

  const gatedRemove = await callWithBilling("/github/remove", {
    revision: 1,
    id: 101,
  });
  assert.equal(gatedRemove.status, 409);
  const gatedRemoveBody = await gatedRemove.json();
  assert.equal(gatedRemoveBody.error, "subscription_active");
  assert.match(gatedRemoveBody.request_id, /^[0-9a-f-]{36}$/);

  // Lookup itself remains available.
  const lookupOk = await callWithBilling("/github/lookup", { login: "alice" });
  assert.equal(lookupOk.status, 200);
  assert.equal(f.lookups(), 2);
});

test("GET /api/account copies valid mar_acq cookie best-effort only when MAR_ANALYTICS_ENABLED=true", async (t) => {
  const original = process.env;
  t.after(() => (process.env = original));
  process.env = { ...original };
  delete process.env.MAR_ANALYTICS_ENABLED;
  t.mock.method(console, "error", () => {});
  const f = fixture();
  const saved: unknown[] = [];
  f.deps.store().saveAcquisition = async (id, attribution) => {
    if (saved.length) throw new Error("ddb");
    saved.push({ id, attribution });
  };
  const attribution = { utm_source: "hn", landing_path: "/lp/a" };
  const cookie = `mar_acq=${encodeURIComponent(JSON.stringify({ ...attribution, extra: "x" }))}`;
  const visit = () => f.call("", undefined, { cookie });
  const { account } = await (await visit()).json();
  assert.equal(saved.length, 0);
  process.env.MAR_ANALYTICS_ENABLED = "true";
  assert.equal((await visit()).status, 200);
  assert.deepEqual(saved, [{ id: account.id, attribution }]);
  assert.equal((await visit()).status, 200);
});
