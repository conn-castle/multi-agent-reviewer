import assert from "node:assert/strict";
import type { TestContext } from "node:test";
import { S3Client, type GetObjectCommand } from "@aws-sdk/client-s3";

export const starterURL = (name: string) =>
  `https://starter.s3.us-east-1.amazonaws.com/bootstrap/${name}/starter.json`;

export function catalogEntry(
  version: string,
  bundle_id: string,
  withdrawn = false,
) {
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
    withdrawn,
    template_url: starterURL(version),
  };
}

export const catalog = (...entries: unknown[]) =>
  JSON.stringify({ protocol: "mar-lifecycle/2", entries });

// Serves store.object as the private releases.json. null is a failed S3 read.
export function catalogStore(t: TestContext) {
  const store = { object: null as string | null, reads: 0 };
  const original = { ...process.env };
  t.after(() => {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  });
  Object.assign(process.env, {
    MAR_RELEASE_CATALOG_BUCKET: "catalog",
    MAR_AWS_ACCOUNT_ID: "123456789012",
    MAR_ARTIFACT_HOST: "dfixture.cloudfront.net",
    MAR_STARTER_BUCKET: "starter",
  });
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
      const bytes = new TextEncoder().encode(store.object);
      return { Body: { transformToByteArray: async () => bytes } };
    },
  );
  return store;
}
