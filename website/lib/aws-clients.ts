import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
import { awsOptions } from "./secure-string.ts";

// Kept in a module without DynamoDB so that the proxy, through auth.ts, can
// import it without loading that SDK.
export { awsOptions, secureStringLoader } from "./secure-string.ts";

function dynamoClient(region: string) {
  return new DynamoDBClient(awsOptions(region));
}

// Each consumer keeps only its own latest client group. Changing a companion
// service endpoint (or the billing table) replaces the entire group.
export function memoizeDynamo<T>() {
  let cached: { key: string; value: T } | undefined;
  return (
    region: string,
    dependency: string,
    create: (db: DynamoDBClient) => T,
  ) => {
    const key = JSON.stringify([
      region,
      process.env.AWS_ENDPOINT_URL ?? "",
      process.env.AWS_ENDPOINT_URL_DYNAMODB ?? "",
      dependency,
    ]);
    if (!cached || cached.key !== key)
      cached = { key, value: create(dynamoClient(region)) };
    return cached;
  };
}
