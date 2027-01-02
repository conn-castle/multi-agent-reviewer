import assert from "node:assert/strict";
import type { TestContext } from "node:test";
import { S3Client, type GetObjectCommand } from "@aws-sdk/client-s3";

export function catalogEntry(version: string, bundle_id: string) {
  const sha256 = "c".repeat(64);
  const artifact = (file: string, bytes: number) => ({
    url: `https://dfixture.cloudfront.net/releases/${version}/${bundle_id}/${sha256}/${file}`,
    sha256,
    bytes,
  });
  return {
    version,
    bundle_id,
    release: artifact("release.json", 100),
    worker: artifact("worker", 200),
    withdrawn: false,
    template_url: `https://starter.s3.us-east-1.amazonaws.com/bootstrap/${version}/starter.json`,
  };
}

export const v1 = catalogEntry("v1.0.0", "d".repeat(64));
export const v2 = catalogEntry("v2.0.0", "e".repeat(64));
export const catalog = (...entries: unknown[]) =>
  JSON.stringify({ protocol: "mar-lifecycle/2", entries });

export const catalogEnv = {
  MAR_RELEASE_CATALOG_BUCKET: "catalog",
  MAR_AWS_ACCOUNT_ID: "123456789012",
  MAR_ARTIFACT_HOST: "dfixture.cloudfront.net",
  MAR_STARTER_BUCKET: "starter",
};

// Serves store.object as the private releases.json. null is a failed S3 read.
export function catalogStore(t: TestContext) {
  const store = { object: null as string | null, reads: 0 };
  const original = process.env;
  t.after(() => (process.env = original));
  process.env = { ...original, ...catalogEnv };
  t.mock.method(console, "error", () => {});
  t.mock.method(
    S3Client.prototype,
    "send",
    async function (this: S3Client, { input }: GetObjectCommand) {
      store.reads++;
      assert.equal(await this.config.region(), "us-east-1");
      assert.deepEqual(input, {
        Bucket: "catalog",
        Key: "releases.json",
        ExpectedBucketOwner: "123456789012",
        Range: `bytes=0-${2 * 1024 ** 2}`,
      });
      if (store.object === null) throw new Error("AccessDenied");
      const bytes = Buffer.from(store.object);
      return { Body: { transformToByteArray: async () => bytes } };
    },
  );
  return store;
}
