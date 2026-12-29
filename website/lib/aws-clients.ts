import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
import { awsOptions } from "./secure-string.ts";

// The proxy imports the SSM loader directly to avoid loading DynamoDB.
export { awsOptions };
export { awsFailureDetails, secureStringLoader } from "./secure-string.ts";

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
      cached = { key, value: create(new DynamoDBClient(awsOptions(region))) };
    return cached;
  };
}
