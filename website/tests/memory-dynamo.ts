import {
  type AttributeValue,
  type DynamoDBClient,
  GetItemCommand,
  QueryCommand,
  TransactWriteItemsCommand,
} from "@aws-sdk/client-dynamodb";

type DynamoRow = Record<string, AttributeValue>;

function compareKeys(a: string, b: string) {
  return Buffer.compare(Buffer.from(a), Buffer.from(b));
}

export function memoryDynamo() {
  let releaseFailure: Error | undefined;
  const rows = new Map<string, DynamoRow>();
  const keyOf = (k: DynamoRow) => `${k.pk.S}\0${k.sk.S}`;

  const put = (row: DynamoRow) => rows.set(keyOf(row), structuredClone(row));
  function matchesCondition(
    existing: DynamoRow | undefined,
    expr?: string,
    names?: Record<string, string>,
    values?: DynamoRow,
  ): boolean {
    if (!expr) return true;
    const resolveName = (token: string) => names?.[token] ?? token;
    if (expr === "attribute_not_exists(pk)") return existing === undefined;
    if (expr === "attribute_exists(pk)") return existing !== undefined;
    if (expr === "version = :version") {
      return (
        existing !== undefined &&
        existing.version?.N === values?.[":version"]?.N
      );
    }
    if (expr === "#owner = :owner AND revision = :revision") {
      return (
        existing !== undefined &&
        existing[resolveName("#owner")]?.S === values?.[":owner"]?.S &&
        existing.revision?.N === values?.[":revision"]?.N
      );
    }
    if (expr === "#data = :data AND leaseUntil > :now") {
      return (
        existing !== undefined &&
        existing[resolveName("#data")]?.S === values?.[":data"]?.S &&
        Number(existing.leaseUntil?.N ?? 0) > Number(values?.[":now"]?.N ?? 0)
      );
    }
    throw new Error(`Unsupported test ConditionExpression: ${expr}`);
  }

  const client = {
    async send(
      command: GetItemCommand | QueryCommand | TransactWriteItemsCommand,
    ) {
      const name = command.constructor.name;
      if (command instanceof GetItemCommand) {
        return { Item: structuredClone(rows.get(keyOf(command.input.Key!))) };
      }
      if (command instanceof QueryCommand) {
        const values = command.input.ExpressionAttributeValues!;
        const pk = values[":pk"].S!;
        const prefix = values[":prefix"]?.S ?? "";
        const { ExclusiveStartKey: exclusiveStartKey, Limit: limit } =
          command.input;
        const start = exclusiveStartKey?.sk.S;
        const matched = [...rows.values()]
          .filter(
            (row) =>
              row.pk.S === pk &&
              row.sk.S!.startsWith(prefix) &&
              (!start || compareKeys(row.sk.S!, start) > 0),
          )
          .sort((a, b) => compareKeys(a.sk.S!, b.sk.S!));
        const page = matched.slice(0, limit);
        const last = page.length < matched.length ? page.at(-1) : undefined;
        return {
          Items: structuredClone(page),
          ...(last ? { LastEvaluatedKey: { pk: last.pk, sk: last.sk } } : {}),
        };
      }
      if (command instanceof TransactWriteItemsCommand) {
        const txItems = command.input.TransactItems!;
        const reasons: { Code: string }[] = [];
        for (const item of txItems) {
          const op =
            item.ConditionCheck ?? item.Put ?? item.Update ?? item.Delete;
          if (!op) throw Error("Empty transaction item");
          const existing = rows.get(
            keyOf("Key" in op ? op.Key! : item.Put!.Item!),
          );
          const ok = matchesCondition(
            existing,
            op.ConditionExpression,
            op.ExpressionAttributeNames,
            op.ExpressionAttributeValues,
          );
          reasons.push({ Code: ok ? "None" : "ConditionalCheckFailed" });
        }
        if (reasons.some((reason) => reason.Code !== "None")) {
          throw Object.assign(new Error("Transaction cancelled"), {
            name: "TransactionCanceledException",
            CancellationReasons: reasons,
          });
        }
        if (
          releaseFailure &&
          txItems.some((item) => item.Put?.Item?.leaseUntil?.N === "0")
        )
          throw releaseFailure;
        for (const item of txItems) {
          if (item.Put) {
            put(item.Put.Item!);
          } else if (item.Delete) {
            const k = item.Delete.Key!;
            rows.delete(keyOf(k));
          } else if (item.Update) {
            const k = item.Update.Key!;
            const existing = rows.get(keyOf(k))!;
            const next = structuredClone(existing);
            next.revision = { N: String(Number(next.revision.N) + 1) };
            rows.set(keyOf(k), next);
          }
        }
        return {};
      }
      throw new Error(`Unsupported DynamoDB test command: ${name}`);
    },
  } as unknown as DynamoDBClient;
  return {
    client,
    table: "fixture",
    items: rows,
    put,
    failRelease(failure?: Error) {
      releaseFailure = failure;
    },
  };
}
