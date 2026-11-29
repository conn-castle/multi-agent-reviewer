import assert from "node:assert/strict";
import { test } from "node:test";
import {
  installationDownloads,
  installationLicenseStore,
} from "../lib/installation-downloads-aws.ts";
import { downloadRenewals, licensing } from "../lib/licensing-aws.ts";
import { stripeBillingStore } from "../lib/stripe-aws.ts";

test("AWS client factories memoize underlying clients and stores while isolating DownloadDependencies wrappers", async () => {
  const original = { ...process.env };
  try {
    Object.assign(process.env, {
      MAR_AWS_REGION: "us-east-1",
      MAR_ACCOUNT_TABLE: "table-a",
      MAR_LICENSE_DELIVERY_KEY: "arn:aws:kms:us-east-1:123456789012:key/a",
      MAR_INSTALLATION_BUCKET: "bucket-a",
      NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY: "pk_test_fixture",
      CLERK_SECRET_KEY: "sk_test_fixture",
      AWS_ENDPOINT_URL_DYNAMODB: "http://127.0.0.1:14566",
    });

    const store1 = installationLicenseStore();
    const store2 = installationLicenseStore();
    assert.equal(store1, store2);

    const deps1 = installationDownloads();
    const deps2 = installationDownloads();
    assert.notEqual(deps1, deps2);
    const originalOwner = deps2.owner;
    deps1.owner = async () => "mutated-owner";
    assert.equal(deps2.owner, originalOwner);

    process.env.MAR_ACCOUNT_TABLE = "table-b";
    const store3 = installationLicenseStore();
    assert.notEqual(store3, store1);

    const licensing1 = await licensing();
    const licensing2 = await licensing();
    assert.equal(licensing1, licensing2);

    process.env.CLERK_SECRET_KEY = "sk_test_rotated";
    const licensing3 = await licensing();
    assert.notEqual(licensing3, licensing1);

    const renewal1 = await downloadRenewals();
    const renewal2 = await downloadRenewals();
    assert.equal(renewal1, renewal2);

    process.env.MAR_INSTALLATION_BUCKET = "bucket-b";
    const renewal3 = await downloadRenewals();
    assert.notEqual(renewal3, renewal1);

    const billing1 = stripeBillingStore();
    const billing2 = stripeBillingStore();
    assert.equal(billing1, billing2);

    process.env.MAR_ACCOUNT_TABLE = "table-c";
    const billing3 = stripeBillingStore();
    assert.notEqual(billing3, billing1);

    process.env.MAR_AWS_REGION = "us-west-2";
    const billing4 = stripeBillingStore();
    assert.notEqual(billing4, billing3);

    process.env.AWS_ENDPOINT_URL = "http://127.0.0.1:14567";
    const billing5 = stripeBillingStore();
    assert.notEqual(billing5, billing4);

    process.env.AWS_ENDPOINT_URL_DYNAMODB = "http://127.0.0.1:14568";
    const billing6 = stripeBillingStore();
    assert.notEqual(billing6, billing5);
  } finally {
    for (const key of Object.keys(process.env))
      if (!(key in original)) delete process.env[key];
    Object.assign(process.env, original);
  }
});
