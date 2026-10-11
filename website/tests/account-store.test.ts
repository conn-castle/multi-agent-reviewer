import assert from "node:assert/strict";
import { test } from "node:test";
import { DynamoDBClient, CreateTableCommand } from "@aws-sdk/client-dynamodb";
import { DynamoAccountStore } from "../lib/account-store.ts";
import { handleAccount } from "../lib/account-http.ts";

const endpoint = process.env.MAR_TEST_DYNAMODB_ENDPOINT;
test(
  "DynamoDB qualification: concurrent creation, atomic edits, stable identities, and shared lookup limits",
  {
    skip: endpoint
      ? false
      : "Set MAR_TEST_DYNAMODB_ENDPOINT to a disposable local DynamoDB endpoint.",
  },
  async () => {
    const url = new URL(endpoint!);
    assert.ok(
      ["127.0.0.1", "localhost", "[::1]"].includes(url.hostname),
      "Qualification must never use a real customer or production table.",
    );
    const client = new DynamoDBClient({
      endpoint,
      region: "us-east-1",
      credentials: { accessKeyId: "synthetic", secretAccessKey: "synthetic" },
      maxAttempts: 2,
    });
    const table = "mar-account-test-" + crypto.randomUUID();
    try {
      await client.send(
        new CreateTableCommand({
          TableName: table,
          BillingMode: "PAY_PER_REQUEST",
          AttributeDefinitions: [
            { AttributeName: "pk", AttributeType: "S" },
            { AttributeName: "sk", AttributeType: "S" },
          ],
          KeySchema: [
            { AttributeName: "pk", KeyType: "HASH" },
            { AttributeName: "sk", KeyType: "RANGE" },
          ],
        }),
      );
      const store = new DynamoAccountStore(client, table);
      let owner = "owner-a";
      const call = (path = "", value?: unknown) =>
        handleAccount(
          new Request(`https://multiagentreviewer.com/api/account${path}`, {
            ...(value === undefined
              ? {}
              : { method: "POST", body: JSON.stringify(value) }),
            headers: {
              origin: "https://multiagentreviewer.com",
              "content-type": "application/json",
            },
          }),
          {
            owner: async () => owner,
            store: () => store,
            lookup: async () => ({
              id: 101,
              login: "alice",
              name: "Alice",
              email: null,
            }),
          },
        );
      const first = await Promise.all(Array.from({ length: 8 }, () => call()));
      assert.ok(first.every((response) => response.status === 200));
      const states = await Promise.all(
        first.map((response) => response.json()),
      );
      assert.equal(new Set(states.map((state) => state.account.id)).size, 1);
      assert.ok(
        states.every(
          (state) =>
            state.account.use === null && !state.account.trialStartedAt,
        ),
      );
      const choices = await Promise.all([
        call("/use", { revision: 0, use: "commercial", confirmed: true }),
        call("/use", { revision: 0, use: "noncommercial", confirmed: true }),
      ]);
      assert.deepEqual(
        choices.map((response) => response.status).sort(),
        [200, 409],
      );
      let state = await (await call()).json();
      if (state.account.use !== "commercial") {
        assert.equal(
          (
            await call("/use", {
              revision: state.account.revision,
              use: "commercial",
              confirmed: true,
            })
          ).status,
          200,
        );
        state = await (await call()).json();
      }
      const additions = await Promise.all([
        call("/github/add", {
          revision: state.account.revision,
          login: "alice",
          id: 101,
        }),
        call("/github/add", {
          revision: state.account.revision,
          login: "alice",
          id: 101,
        }),
      ]);
      assert.deepEqual(
        additions.map((response) => response.status).sort(),
        [200, 409],
      );
      state = await (await call()).json();
      assert.equal(state.github.length, 1);
      assert.equal(state.github[0].email, null);
      const revision = state.account.revision;
      assert.equal(
        (await call("/github/add", { revision, login: "alice", id: 101 }))
          .status,
        200,
      );
      assert.equal((await (await call()).json()).account.revision, revision);
      owner = "owner-b";
      assert.deepEqual((await (await call()).json()).github, []);
      owner = "owner-a";
      assert.equal(
        (await call("/github/remove", { revision, id: 101 })).status,
        200,
      );
      assert.deepEqual((await (await call()).json()).github, []);
      const limits = await Promise.all(
        Array.from({ length: 22 }, () =>
          store.limitLookup("rate-owner").then(
            () => 200,
            (error) => error.status,
          ),
        ),
      );
      assert.equal(limits.filter((status) => status === 200).length, 20);
      assert.equal(limits.filter((status) => status === 429).length, 2);
    } finally {
      client.destroy();
    }
  },
);
