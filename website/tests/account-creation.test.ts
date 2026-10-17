import assert from "node:assert/strict";
import { test } from "node:test";
import {
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  type AttributeValue,
} from "@aws-sdk/client-dynamodb";
import { DynamoAccountStore } from "../lib/account-store.ts";

type Item = Record<string, AttributeValue>;
function fixture(
  code: string,
  winnerVisible: boolean,
  succeedsOnRetry = false,
) {
  const winner: Item = {
    pk: { S: "account/winning-account" },
    sk: { S: "account" },
    id: { S: "winning-account" },
    owner: { S: "new-owner" },
    revision: { N: "0" },
    createdAt: { S: "2026-10-17T00:00:00Z" },
  };
  let account: Item | undefined;
  let attempts = 0;
  const failure = Object.assign(
    new Error("Injected database creation failure"),
    {
      name: "TransactionCanceledException",
      CancellationReasons: [{ Code: code }, { Code: "None" }],
    },
  );
  const client = {
    async send(
      command: GetItemCommand | QueryCommand | TransactWriteItemsCommand,
    ) {
      if (command instanceof GetItemCommand) {
        if (command.input.Key!.pk.S!.startsWith("owner/"))
          return { Item: account ? { id: account.id } : undefined };
        return { Item: account };
      }
      if (command instanceof QueryCommand) return { Items: [] };
      attempts++;
      if (succeedsOnRetry && attempts > 1) {
        account = command.input.TransactItems![1].Put!.Item!;
        return {};
      }
      if (winnerVisible) account = winner;
      throw failure;
    },
  } as unknown as DynamoDBClient;
  return {
    store: new DynamoAccountStore(client, "fixture"),
    failure,
    attempts: () => attempts,
  };
}

for (const code of ["ConditionalCheckFailed", "TransactionConflict"]) {
  test(`concurrent first account loads use the saved winner after ${code}`, async () => {
    const f = fixture(code, true);
    const saved = await f.store.workspace("new-owner");
    assert.equal(saved.account.id, "winning-account");
    assert.equal(saved.account.owner, "new-owner");
    assert.deepEqual(saved.github, []);
    assert.equal(f.attempts(), 1);
  });
}

test("first account load recovers when the conflicting transaction has not committed yet", async () => {
  const f = fixture("TransactionConflict", false, true);
  const saved = await f.store.workspace("new-owner");
  assert.equal(saved.account.owner, "new-owner");
  assert.ok(saved.account.id);
  assert.equal(f.attempts(), 2);
});

test("persistent transaction contention fails within the creation retry bound", async () => {
  const f = fixture("TransactionConflict", false);
  await assert.rejects(
    f.store.workspace("new-owner"),
    (error) => error === f.failure,
  );
  assert.ok(f.attempts() > 1 && f.attempts() <= 4);
});

for (const code of ["ValidationError", "AccessDeniedException"]) {
  test(`account creation does not hide or retry ${code}`, async () => {
    const f = fixture(code, false);
    await assert.rejects(
      f.store.workspace("new-owner"),
      (error) => error === f.failure,
    );
    assert.equal(f.attempts(), 1);
  });
}
