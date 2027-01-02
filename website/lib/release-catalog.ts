import { GetObjectCommand, S3Client } from "@aws-sdk/client-s3";
import {
  catalogKey,
  catalogLimit,
  parseCatalog,
} from "./release-catalog-document.ts";
import { awsOptions } from "./secure-string.ts";

let cached: { key: string; client: S3Client } | undefined;

// The publisher stack, and so its artifact and catalog buckets, is only in us-east-1.
export function publisherS3() {
  const key = JSON.stringify([
    process.env.AWS_ENDPOINT_URL ?? "",
    process.env.AWS_ENDPOINT_URL_S3 ?? "",
  ]);
  if (cached?.key !== key)
    cached = { key, client: new S3Client(awsOptions("us-east-1")) };
  return cached.client;
}

// Read on every request and never kept, so a promotion or withdrawal applies
// without a deployment and a failed read cannot serve an old catalog.
export async function releaseCatalog() {
  const bucket = process.env.MAR_RELEASE_CATALOG_BUCKET,
    owner = process.env.MAR_AWS_ACCOUNT_ID,
    host = process.env.MAR_ARTIFACT_HOST,
    starterBucket = process.env.MAR_STARTER_BUCKET;
  if (!bucket || !owner || !host || !starterBucket)
    throw new Error("Release catalog storage is not configured");
  const { Body } = await publisherS3().send(
    new GetObjectCommand({
      Bucket: bucket,
      Key: catalogKey,
      ExpectedBucketOwner: owner,
      // One byte over the limit, which parseCatalog then refuses.
      Range: `bytes=0-${catalogLimit}`,
    }),
  );
  if (!Body) throw new Error("Release catalog object has no body");
  return parseCatalog(await Body.transformToByteArray(), {
    host,
    starterBucket,
  });
}

export function catalogUnavailable(error: unknown) {
  console.error(
    JSON.stringify({
      level: "error",
      event: "release_catalog_unavailable",
      reason: (error as Error).message,
    }),
  );
  return Response.json(
    { error: "Release catalog configuration is invalid" },
    { status: 503, headers: { "Cache-Control": "no-store" } },
  );
}
