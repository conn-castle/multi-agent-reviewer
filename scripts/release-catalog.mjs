#!/usr/bin/env node
// Operator changes to releases.json, the private release catalog the website
// reads on every request. Entries are only added or marked withdrawn, never
// removed. See docs/ecr-public-distribution.md#publishing-the-update-catalog.
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { parseArgs } from "node:util";
import { pathToFileURL } from "node:url";
import {
  awsCLI,
  readPublic,
  sha256,
  stackName,
  validateArtifactDestination,
  vendorAccount,
} from "./publish-public-artifacts.mjs";
import {
  catalogKey,
  catalogLimit,
  latestEntry,
  parseCatalog,
} from "../website/lib/release-catalog-document.ts";

const need = (ok, message) => {
  if (!ok) throw new Error(message);
};

function openCatalog(aws, account, work) {
  need(
    aws(["sts", "get-caller-identity"]).Account === account,
    "The release catalog requires the configured vendor account",
  );
  const stacks = aws(["cloudformation", "describe-stacks", "--stack-name", stackName]);
  const { domain } = validateArtifactDestination(stacks, account);
  const output = (name) => {
    const value = stacks.Stacks[0].Outputs.find((o) => o.OutputKey === name)?.OutputValue;
    need(value, `The publisher stack has no ${name} output; update the stack first`);
    return value;
  };
  const approved = { host: domain, starterBucket: output("StarterBucketName") };
  const object = [
    "--bucket", output("ReleaseCatalogBucketName"),
    "--key", catalogKey,
    "--expected-bucket-owner", account,
  ];
  let reads = 0;
  function read() {
    const file = path.join(work, `read-${reads++}`);
    // One byte over the limit, which parseCatalog then refuses.
    const got = aws(["s3api", "get-object", ...object, "--range", `bytes=0-${catalogLimit}`, file]);
    return { raw: fs.readFileSync(file), etag: got.ETag, version_id: got.VersionId };
  }
  // Validates the exact bytes the website will load.
  function encode(catalog) {
    const raw = Buffer.from(JSON.stringify(catalog));
    parseCatalog(raw, approved);
    return raw;
  }
  function write(raw, condition) {
    const file = path.join(work, "write");
    fs.writeFileSync(file, raw);
    try {
      aws(["s3api", "put-object", ...object, "--body", file, "--content-type", "application/json", ...condition]);
    } catch (error) {
      if (["PreconditionFailed", "412", "ConditionalRequestConflict", "409"].includes(error.awsCode))
        throw new Error("The stored catalog is not the expected one, so nothing was written. Run inspect, then retry", { cause: error });
      // The write may have succeeded although its reply was lost: read it back.
      if (!error.ambiguous) throw error;
    }
    const stored = read();
    need(stored.raw.equals(raw), "The stored catalog differs from the one written. Run inspect before any retry");
    return stored;
  }
  return { read, encode, write, parse: (raw) => parseCatalog(raw, approved) };
}

function publishedEntry(receipt, account, templateURL) {
  need(
    receipt?.schema === "mar-publication-receipt/1" &&
      receipt.mode === "release" &&
      receipt.status === "complete" &&
      receipt.identity?.Account === account,
    "Promotion requires the vendor account's completed publication receipt.json",
  );
  return {
    version: receipt.source.version,
    bundle_id: receipt.source.bundle_id,
    release: receipt.published.release,
    worker: receipt.published.worker,
    withdrawn: false,
    template_url: templateURL,
  };
}

const required = {
  inspect: [],
  seed: ["catalog"],
  promote: ["receipt", "starter", "template-url"],
  withdraw: ["version"],
};

export async function changeCatalog(
  command,
  options = {},
  { aws = awsCLI, readURL = readPublic, env = process.env } = {},
) {
  const { "allow-no-active-release": allowNone, ...given } = options;
  need(
    Object.hasOwn(required, command) &&
      Object.keys(given).sort().join() === [...required[command]].sort().join() &&
      (allowNone === undefined || command === "withdraw"),
    `Usage: release-catalog.mjs ${Object.entries(required)
      .map(([name, flags]) => [name, ...flags.map((flag) => `--${flag} VALUE`)].join(" "))
      .join(" | ")} [--allow-no-active-release]`,
  );
  const account = vendorAccount(env);
  const work = fs.mkdtempSync(path.join(os.tmpdir(), "mar-release-catalog-"));
  try {
    const store = openCatalog(aws, account, work);
    const report = ({ raw, version_id }, previous) => {
      const catalog = store.parse(raw);
      return { version_id, previous_version_id: previous?.version_id, latest: latestEntry(catalog)?.version ?? null, catalog };
    };
    if (command === "seed") {
      const raw = store.encode(store.parse(fs.readFileSync(options.catalog)));
      return report(store.write(raw, ["--if-none-match", "*"]));
    }
    const current = store.read();
    if (command === "inspect") return report(current);
    const catalog = store.parse(current.raw);
    if (command === "promote") {
      const receipt = JSON.parse(fs.readFileSync(options.receipt, "utf8"));
      catalog.entries.unshift(publishedEntry(receipt, account, options["template-url"]));
    } else {
      const entry = catalog.entries.find((e) => e.version === options.version);
      need(entry && !entry.withdrawn, `${options.version} is not an active catalog entry`);
      entry.withdrawn = true;
      need(
        latestEntry(catalog) || allowNone,
        `${options.version} is the last active release. Withdrawing it stops new installations, retries and renewals; pass --allow-no-active-release to do so`,
      );
    }
    const raw = store.encode(catalog);
    if (command === "promote") {
      const starter = fs.readFileSync(options.starter);
      try {
        await readURL(options["template-url"], { sha256: sha256(starter), bytes: starter.length });
      } catch (error) {
        throw new Error(`The template URL does not serve the --starter file: ${error.message}`, { cause: error });
      }
    }
    return report(store.write(raw, ["--if-match", current.etag]), current);
  } finally {
    fs.rmSync(work, { recursive: true, force: true });
  }
}

async function main() {
  const { values, positionals } = parseArgs({
    allowPositionals: true,
    options: {
      catalog: { type: "string" },
      receipt: { type: "string" },
      starter: { type: "string" },
      "template-url": { type: "string" },
      version: { type: "string" },
      "allow-no-active-release": { type: "boolean" },
    },
  });
  need(positionals.length === 1, "Name one command: inspect, seed, promote or withdraw");
  console.log(JSON.stringify(await changeCatalog(positionals[0], values), null, 2));
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href)
  main().catch((error) => {
    console.error(`Release catalog ${process.argv[2] ?? ""} failed: ${error.message}`);
    process.exitCode = 1;
  });
