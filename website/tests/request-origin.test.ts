import assert from "node:assert/strict";
import { test } from "node:test";
import { handleAccount } from "../lib/account-http.ts";
import { handleInstallationAccount, safely } from "../lib/license-http.ts";
import type { AccountRecord, AccountStore } from "../lib/account.ts";
import type { Licensing } from "../lib/licensing.ts";

test("private HTTPS review writes enforce browser origin and accept forwarding only for configured development", async () => {
  const before = {
    mode: process.env.NODE_ENV,
    host: process.env.MAR_WEBSITE_DEV_HOST,
  };
  const account: AccountRecord = {
    id: "account",
    owner: "owner",
    revision: 0,
    createdAt: "2026-10-18T00:00:00Z",
  };
  const cases = [
    { name: "configured private HTTPS review", status: 200 },
    {
      name: "foreign browser origin",
      origin: "https://attacker.example",
      status: 403,
    },
    {
      name: "unconfigured forwarding",
      forwarded: "attacker.example:8497",
      status: 403,
    },
    {
      name: "production rejects forwarding claims",
      mode: "production",
      status: 403,
    },
  ];
  try {
    for (const scenario of cases) {
      Object.assign(process.env, { NODE_ENV: scenario.mode ?? "development" });
      process.env.MAR_WEBSITE_DEV_HOST = "review.example";
      let changes = 0,
        lookups = 0;
      const request = (path: string, body: unknown) =>
        new Request("http://localhost:3000" + path, {
          method: "POST",
          headers: {
            host: "localhost:3000",
            origin: scenario.origin ?? "https://review.example:8497",
            "x-forwarded-host": scenario.forwarded ?? "review.example:8497",
            "x-forwarded-proto": "https",
            "content-type": "application/json",
          },
          body: JSON.stringify(body),
        });
      const license = await safely("test_review_origin", () =>
        handleInstallationAccount(
          request("/api/account/installations/use", {
            installation_id: "c39b4041-1eb8-4811-9654-23ebd3e24a43",
            confirmed: true,
            revision: 0,
            use: "commercial",
          }),
          async () => ({
            service: {
              async changeUse() {
                changes++;
              },
              async installations() {
                return [];
              },
            } as unknown as Licensing,
            account,
          }),
        ),
      );
      const lookup = await handleAccount(
        request("/api/account/github/lookup", { login: "octocat" }),
        {
          owner: async () => "owner",
          store: () =>
            ({
              async limitLookup() {},
              async workspace() {
                return { account, github: [] };
              },
              async add() {
                throw Error("Unexpected mutation");
              },
              async remove() {
                throw Error("Unexpected mutation");
              },
            }) satisfies AccountStore,
          lookup: async (login) => {
            lookups++;
            return { id: 77, login, name: null, email: null };
          },
        },
      );
      assert.equal(
        license.status,
        scenario.status,
        scenario.name + " license boundary",
      );
      assert.equal(
        lookup.status,
        scenario.status,
        scenario.name + " account boundary",
      );
      assert.equal(changes, scenario.status === 200 ? 1 : 0, scenario.name);
      assert.equal(lookups, scenario.status === 200 ? 1 : 0, scenario.name);
    }
  } finally {
    if (before.mode === undefined)
      Reflect.deleteProperty(process.env, "NODE_ENV");
    else Object.assign(process.env, { NODE_ENV: before.mode });
    if (before.host === undefined) delete process.env.MAR_WEBSITE_DEV_HOST;
    else process.env.MAR_WEBSITE_DEV_HOST = before.host;
  }
});
