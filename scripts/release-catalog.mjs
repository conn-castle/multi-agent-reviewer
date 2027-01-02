#!/usr/bin/env node
// See docs/ecr-public-distribution.md#publishing-the-update-catalog.
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { parseArgs } from "node:util";
import { pathToFileURL } from "node:url";
import {
  awsCLI, readPublic, sha256, stackName, validateArtifactDestination, vendorAccount,
} from "./publish-public-artifacts.mjs";
import { catalogKey, catalogLimit, parseCatalog } from "../website/lib/release-catalog-document.ts";

const required = {
  inspect: [],
  seed: ["catalog"],
  promote: ["receipt", "starter", "template-url"],
  withdraw: ["version"],
};

function catalogDestination(aws, account) {
  if (aws(["sts", "get-caller-identity"]).Account !== account)
    throw new Error("The release catalog requires the configured vendor account");
  const stacks = aws(["cloudformation", "describe-stacks", "--stack-name", stackName]);
  const { domain } = validateArtifactDestination(stacks, account);
  const output = (name) => {
    const value = stacks.Stacks[0].Outputs.find(o => o.OutputKey === name)?.OutputValue;
    if (!value) throw new Error(`The publisher stack has no ${name} output; update the stack first`);
    return value;
  };
  return {
    bucket: output("ReleaseCatalogBucketName"),
    host: domain,
    starterBucket: output("StarterBucketName"),
  };
}

function promotion(options, account) {
  const receipt = JSON.parse(fs.readFileSync(options.receipt, "utf8"));
  if (receipt?.schema !== "mar-publication-receipt/1" || receipt.mode !== "release" ||
      receipt.status !== "complete" || receipt.identity?.Account !== account ||
      !receipt.source || !receipt.published)
    throw new Error("Promotion requires the vendor account's completed publication receipt.json");
  const { version, bundle_id } = receipt.source;
  const { release, worker } = receipt.published;
  return { version, bundle_id, release, worker, withdrawn: false, template_url: options["template-url"] };
}

export async function changeCatalog(
  command,
  options = {},
  { aws = awsCLI, readURL = readPublic, env = process.env } = {},
) {
  const { "allow-no-active-release": allowNone, ...given } = options;
  if (!Object.hasOwn(required, command) || (allowNone !== undefined && command !== "withdraw") ||
      Object.keys(given).length !== required[command].length || !required[command].every(k => given[k]))
    throw new Error("Usage: release-catalog.mjs inspect | seed --catalog FILE | " +
      "promote --receipt FILE --starter FILE --template-url URL | withdraw --version TAG [--allow-no-active-release]");

  const account = vendorAccount(env);
  const destination = catalogDestination(aws, account);
  const object = [
    "--bucket", destination.bucket, "--key", catalogKey, "--expected-bucket-owner", account,
  ];
  const work = fs.mkdtempSync(path.join(os.tmpdir(), "mar-release-catalog-"));
  function read(name) {
    const file = path.join(work, name);
    const got = aws(["s3api", "get-object", ...object, "--range", `bytes=0-${catalogLimit}`, file]);
    return { raw: fs.readFileSync(file), etag: got.ETag, version_id: got.VersionId };
  }
  try {
    const seed = command === "seed";
    const current = seed ? { raw: fs.readFileSync(options.catalog) } : read("current");
    const { catalog, latest } = parseCatalog(current.raw, destination);
    if (command === "inspect")
      return { version_id: current.version_id, latest: latest?.version ?? null, catalog };
    if (command === "promote") {
      catalog.entries.unshift(promotion(options, account));
    } else if (command === "withdraw") {
      const entry = catalog.entries.find(e => e.version === options.version && !e.withdrawn);
      if (!entry) throw new Error(`${options.version} is not an active catalog entry`);
      entry.withdrawn = true;
    }

    // Validate the proposed change before contacting any URL or writing to S3.
    const raw = Buffer.from(JSON.stringify(catalog));
    const next = parseCatalog(raw, destination);
    if (command === "withdraw" && !next.latest && !allowNone)
      throw new Error(`${options.version} is the last active release. Pass --allow-no-active-release to stop installations, retries and renewals.`);
    if (command === "promote") {
      const starter = fs.readFileSync(options.starter);
      try {
        await readURL(options["template-url"], { sha256: sha256(starter), bytes: starter.length });
      } catch (error) {
        throw new Error(`The template URL does not serve the --starter file: ${error.message}`, { cause: error });
      }
    }
    const file = path.join(work, "write");
    fs.writeFileSync(file, raw);
    const condition = seed ? ["--if-none-match", "*"] : ["--if-match", current.etag];
    try {
      aws(["s3api", "put-object", ...object, "--body", file, "--content-type", "application/json", ...condition]);
    } catch (error) {
      if (["PreconditionFailed", "412", "ConditionalRequestConflict", "409"].includes(error.awsCode))
        throw new Error("The stored catalog is not the expected one, so nothing was written. Run inspect, then retry", { cause: error });
      // A lost reply may still mean the write succeeded.
      if (!error.ambiguous) throw error;
    }
    const stored = read("readback");
    if (!stored.raw.equals(raw))
      throw new Error("The stored catalog differs from the one written. Run inspect before any retry");
    return {
      version_id: stored.version_id,
      previous_version_id: current.version_id,
      latest: next.latest?.version ?? null,
      catalog,
    };
  } finally {
    fs.rmSync(work, { recursive: true, force: true });
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    const { values, positionals } = parseArgs({
      allowPositionals: true,
      options: {
        ...Object.fromEntries(Object.values(required).flat().map(k => [k, { type: "string" }])),
        "allow-no-active-release": { type: "boolean" },
      },
    });
    if (positionals.length !== 1) throw new Error("Name one command: inspect, seed, promote or withdraw");
    console.log(JSON.stringify(await changeCatalog(positionals[0], values), null, 2));
  } catch (error) {
    console.error(`Release catalog ${process.argv[2] ?? ""} failed: ${error.message}`);
    process.exitCode = 1;
  }
}
