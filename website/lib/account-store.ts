import {
  DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
  UpdateItemCommand,
  type AttributeValue,
  type TransactWriteItem,
} from "@aws-sdk/client-dynamodb";
import { randomUUID } from "node:crypto";
import {
  AccountError,
  accountConflict,
  type AccountRecord,
  type AccountStore,
  type AccountUse,
  type AccountWorkspace,
  type GitHubAccount,
} from "./account.ts";

type Item = Record<string, AttributeValue>;
const key = (pk: string, sk: string) => ({ pk: { S: pk }, sk: { S: sk } });
function text(item: Item, field: string): string {
  const value = item[field]?.S;
  if (value === undefined) throw new Error("Invalid saved account record.");
  return value;
}
function number(item: Item, field: string): number {
  const value = Number(item[field]?.N);
  if (!Number.isSafeInteger(value) || value < 0)
    throw new Error("Invalid saved account number.");
  return value;
}
function accountFrom(item: Item): AccountRecord {
  const use = item.use?.S ?? null;
  if (use !== null && use !== "commercial" && use !== "noncommercial")
    throw new Error("Invalid saved use declaration.");
  return {
    id: text(item, "id"),
    owner: text(item, "owner"),
    revision: number(item, "revision"),
    use,
    createdAt: text(item, "createdAt"),
  };
}
function profileFrom(item: Item): GitHubAccount {
  return {
    id: number(item, "id"),
    login: text(item, "login"),
    name: item.name?.S ?? null,
    email: item.email?.S ?? null,
  };
}
function conditionalFailure(error: unknown) {
  if (!(error instanceof Error)) return false;
  if (error.name === "ConditionalCheckFailedException") return true;
  if (error.name !== "TransactionCanceledException") return false;
  const reasons = (
    error as Error & { CancellationReasons?: { Code?: string }[] }
  ).CancellationReasons;
  return Boolean(
    reasons?.some((reason) => reason.Code === "ConditionalCheckFailed"),
  );
}

export class DynamoAccountStore implements AccountStore {
  private readonly client: DynamoDBClient;
  private readonly table: string;
  constructor(client: DynamoDBClient, table: string) {
    this.client = client;
    this.table = table;
  }
  private async get(pk: string, sk: string) {
    return (
      await this.client.send(
        new GetItemCommand({
          TableName: this.table,
          Key: key(pk, sk),
          ConsistentRead: true,
        }),
      )
    ).Item;
  }
  private async ownerAccount(owner: string): Promise<AccountRecord> {
    const mapping = await this.get(`owner/${owner}`, "account");
    if (mapping) {
      const saved = await this.get(`account/${text(mapping, "id")}`, "account");
      if (!saved) throw new Error("The account owner mapping has no account.");
      const account = accountFrom(saved);
      if (account.owner !== owner)
        throw new Error("The account owner mapping is invalid.");
      return account;
    }
    const account: AccountRecord = {
      id: randomUUID(),
      owner,
      revision: 0,
      use: null,
      createdAt: new Date().toISOString(),
    };
    try {
      await this.client.send(
        new TransactWriteItemsCommand({
          ClientRequestToken: randomUUID(),
          TransactItems: [
            {
              Put: {
                TableName: this.table,
                Item: {
                  ...key(`owner/${owner}`, "account"),
                  id: { S: account.id },
                },
                ConditionExpression: "attribute_not_exists(pk)",
              },
            },
            {
              Put: {
                TableName: this.table,
                Item: {
                  ...key(`account/${account.id}`, "account"),
                  id: { S: account.id },
                  owner: { S: owner },
                  revision: { N: "0" },
                  createdAt: { S: account.createdAt },
                },
                ConditionExpression: "attribute_not_exists(pk)",
              },
            },
          ],
        }),
      );
    } catch (error) {
      if (!conditionalFailure(error)) throw error;
      // Concurrent first requests must converge on the winning owner mapping.
      const winner = await this.get(`owner/${owner}`, "account");
      if (!winner) throw error;
      return this.ownerAccount(owner);
    }
    return account;
  }
  async workspace(owner: string): Promise<AccountWorkspace> {
    // Query pages are consistent individually. The revision guards the entire
    // snapshot against concurrent assignment changes between pages.
    for (let attempt = 0; attempt < 3; attempt++) {
      const account = await this.ownerAccount(owner);
      const github: GitHubAccount[] = [];
      let cursor: Item | undefined;
      do {
        const page = await this.client.send(
          new QueryCommand({
            TableName: this.table,
            ConsistentRead: true,
            KeyConditionExpression: "pk = :pk AND begins_with(sk, :prefix)",
            ExpressionAttributeValues: {
              ":pk": { S: `account/${account.id}` },
              ":prefix": { S: "github/" },
            },
            ExclusiveStartKey: cursor,
          }),
        );
        github.push(...(page.Items ?? []).map(profileFrom));
        cursor = page.LastEvaluatedKey;
      } while (cursor);
      const latest = await this.ownerAccount(owner);
      if (latest.revision === account.revision) {
        github.sort((a, b) => a.login.localeCompare(b.login));
        return { account, github };
      }
    }
    return accountConflict();
  }
  async account(id: string): Promise<AccountRecord> {
    const item = await this.get(`account/${id}`, "account");
    if (!item) throw new Error("The registered licensing account is missing.");
    return accountFrom(item);
  }
  private revisionUpdate(
    account: AccountRecord,
    use?: AccountUse,
  ): TransactWriteItem {
    return {
      Update: {
        TableName: this.table,
        Key: key(`account/${account.id}`, "account"),
        ConditionExpression: "#owner = :owner AND revision = :revision",
        UpdateExpression:
          "SET revision = revision + :one" + (use ? ", #use = :use" : ""),
        ExpressionAttributeNames: {
          "#owner": "owner",
          ...(use ? { "#use": "use" } : {}),
        },
        ExpressionAttributeValues: {
          ":owner": { S: account.owner },
          ":revision": { N: String(account.revision) },
          ":one": { N: "1" },
          ...(use ? { ":use": { S: use } } : {}),
        },
      },
    };
  }
  private async mutate(items: TransactWriteItem[]) {
    try {
      await this.client.send(
        new TransactWriteItemsCommand({
          ClientRequestToken: randomUUID(),
          TransactItems: items,
        }),
      );
    } catch (error) {
      if (conditionalFailure(error)) accountConflict();
      throw error;
    }
  }
  async changeUse(account: AccountRecord, use: AccountUse) {
    await this.mutate([this.revisionUpdate(account, use)]);
  }
  async add(account: AccountRecord, profile: GitHubAccount) {
    await this.mutate([
      this.revisionUpdate(account),
      {
        Put: {
          TableName: this.table,
          ConditionExpression: "attribute_not_exists(pk)",
          Item: {
            ...key(`account/${account.id}`, `github/${profile.id}`),
            id: { N: String(profile.id) },
            login: { S: profile.login },
            ...(profile.name === null ? {} : { name: { S: profile.name } }),
            ...(profile.email === null ? {} : { email: { S: profile.email } }),
          },
        },
      },
    ]);
  }
  async remove(account: AccountRecord, id: number) {
    await this.mutate([
      this.revisionUpdate(account),
      {
        Delete: {
          TableName: this.table,
          Key: key(`account/${account.id}`, `github/${id}`),
          ConditionExpression: "attribute_exists(pk)",
        },
      },
    ]);
  }
  async limitLookup(owner: string) {
    const minute = Math.floor(Date.now() / 60_000);
    try {
      await this.client.send(
        new UpdateItemCommand({
          TableName: this.table,
          Key: key(`lookup/${owner}`, String(minute)),
          UpdateExpression: "SET expiresAt = :expiry ADD attempts :one",
          ConditionExpression:
            "attribute_not_exists(attempts) OR attempts < :limit",
          ExpressionAttributeValues: {
            ":expiry": { N: String(minute * 60 + 120) },
            ":one": { N: "1" },
            ":limit": { N: "20" },
          },
        }),
      );
    } catch (error) {
      if (conditionalFailure(error))
        throw new AccountError(
          429,
          "lookup_limit",
          "Too many lookups. Wait a minute, then try again.",
        );
      throw error;
    }
  }
}

let store: DynamoAccountStore | undefined;
export function accountStore(): DynamoAccountStore {
  if (store) return store;
  const region = process.env.MAR_AWS_REGION;
  const table = process.env.MAR_ACCOUNT_TABLE;
  if (!region || !table)
    throw new Error("Website account storage is not configured.");
  store = new DynamoAccountStore(
    new DynamoDBClient({
      region,
      maxAttempts: 2,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    }),
    table,
  );
  return store;
}
