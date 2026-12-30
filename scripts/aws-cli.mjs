import { execFileSync } from "node:child_process";

export function validateRegionAndAccount(values) {
  if (!values.region || !/^[a-z]{2}(?:-[a-z]+)+-\d+$/.test(values.region)) {
    throw new Error("--region is required and must be a valid AWS region");
  }
  if (values.account !== undefined && !/^\d{12}$/.test(values.account)) {
    throw new Error("--account must be a 12-digit AWS account ID");
  }
}

export function getCallerIdentity(call, expectedAccount) {
  const identity = call(["sts", "get-caller-identity"]);
  const account = identity?.Account;
  if (!account) {
    throw new Error("Could not determine AWS account ID from sts get-caller-identity");
  }
  if (expectedAccount && account !== expectedAccount) {
    throw new Error(
      `Connected AWS account ${account} does not match expected --account ${expectedAccount}`,
    );
  }
  return identity;
}

export function defaultSleep(ms, signal) {
  if (signal?.aborted) {
    return Promise.reject(createAbortError(signal.reason));
  }
  return new Promise((resolvePromise, rejectPromise) => {
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolvePromise();
    }, ms);
    const onAbort = () => {
      clearTimeout(timer);
      rejectPromise(createAbortError(signal.reason));
    };
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

function createAbortError(reason) {
  const err = new Error(reason ? `Interrupted: ${reason}` : "Interrupted");
  err.name = "AbortError";
  return err;
}

export function awsCLI(args, { region, profile, maxAttempts = 2, useTimeout = false } = {}) {
  try {
    const cliArgs = [...args, "--output", "json", "--no-cli-pager"];
    if (region) cliArgs.push("--region", region);
    if (profile) cliArgs.push("--profile", profile);
    if (useTimeout) cliArgs.unshift("-k", "5s", "60s", "aws");
    const raw = execFileSync(useTimeout ? "timeout" : "aws", cliArgs, {
      encoding: "utf8",
      timeout: useTimeout ? 65000 : 60000,
      killSignal: useTimeout ? "SIGTERM" : "SIGKILL",
      maxBuffer: 16 << 20,
      env: {
        ...process.env,
        AWS_MAX_ATTEMPTS: String(maxAttempts),
        AWS_CLI_AUTO_PROMPT: "off",
      },
      stdio: ["ignore", "pipe", "pipe"],
    });
    const trimmed = String(raw ?? "").trim();
    return trimmed ? JSON.parse(trimmed) : {};
  } catch (error) {
    const stderr = String(error?.stderr ?? "");
    const code = stderr.match(/An error occurred \(([A-Za-z0-9._-]+)\)/)?.[1];
    const message = stderr.split("\n").find((line) => line.trim()) || error.message;
    const err = new Error(
      `AWS ${args[0]} ${args[1]} failed${code ? ` (${code})` : ""}: ${message}`,
    );
    err.awsCode = code;
    err.stderr = stderr;
    err.signal = error?.signal ?? null;
    err.status = Number.isInteger(error?.status) ? error.status : null;
    throw err;
  }
}

export function createNotFoundHandlers(extraCodes = []) {
  const codes = new Set([
    "ResourceNotFoundException",
    "ResourceNotFound",
    "DBClusterNotFound",
    "DBClusterNotFoundFault",
    "DBInstanceNotFound",
    "DBInstanceNotFoundFault",
    "DBClusterSnapshotNotFound",
    "DBClusterSnapshotNotFoundFault",
    ...extraCodes,
  ]);

  function isNotFound(error, ...extraPatterns) {
    if (!error) return false;
    if (error.awsCode && codes.has(error.awsCode)) return true;
    const text = `${error.message ?? ""} ${error.stderr ?? ""}`;
    if (error.awsCode === "ValidationError" && /does not exist/i.test(text)) return true;
    return extraPatterns.some((pattern) => pattern.test(text));
  }

  function ignoreSyncNotFound(fn, ...extraPatterns) {
    try {
      return fn();
    } catch (error) {
      if (isNotFound(error, ...extraPatterns)) return null;
      throw error;
    }
  }

  return { isNotFound, ignoreSyncNotFound };
}

const nextToken = ["--next-token", (page) => page.NextToken];
const lowerCaseToken = ["--next-token", (page) => page.nextToken];
const rdsMarker = ["--marker", (page) => page.Marker];
const iamMarker = ["--marker", (page) => page.IsTruncated && page.Marker];
const kmsMarker = ["--marker", (page) => page.Truncated && page.NextMarker];
const pagination = {
  "backup list-backup-vaults": nextToken,
  "backup list-recovery-points-by-backup-vault": nextToken,
  "backup list-tags": nextToken,
  "cloudformation list-stack-resources": nextToken,
  "codebuild list-builds-for-project": lowerCaseToken,
  "dynamodb list-tables": ["--exclusive-start-table-name", (page) => page.LastEvaluatedTableName],
  "ecs list-tasks": lowerCaseToken,
  "iam list-attached-role-policies": iamMarker,
  "iam list-role-policies": iamMarker,
  "kms list-keys": kmsMarker,
  "kms list-resource-tags": kmsMarker,
  "rds describe-db-cluster-snapshots": rdsMarker,
  "rds describe-db-clusters": rdsMarker,
  "rds describe-db-instances": rdsMarker,
  "ssm get-parameters-by-path": nextToken,
  "stepfunctions list-executions": lowerCaseToken,
};

export function* awsPages(call, args) {
  const command = `${args[0]} ${args[1]}`;
  const config = pagination[command];
  if (!config) throw new Error(`Pagination is not configured for aws ${command}`);
  const [flag, next] = config;
  let token;
  do {
    const page = call(token ? [...args, flag, token] : [...args]);
    yield page;
    token = page && next(page);
  } while (token);
}

export function* awsItems(call, args, field) {
  for (const page of awsPages(call, args)) yield* page?.[field] ?? [];
}

export function listStackResources(call, stackName) {
  const args = ["cloudformation", "list-stack-resources", "--stack-name", stackName];
  return [...awsItems(call, args, "StackResourceSummaries")];
}

export async function waitUntil(checkFn, description, { sleep, signal, maxAttempts = 60, intervalMs = 5000 }) {
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    if (signal?.aborted) {
      throw createAbortError(signal.reason);
    }
    const result = await checkFn(attempt);
    if (result.done) return result.value;
    if (attempt + 1 < maxAttempts) {
      await sleep(intervalMs, signal);
    }
  }
  throw new Error(`Timed out waiting for ${description}`);
}

export function waitUntilAbsent(checkFn, description, options) {
  return waitUntil(
    async (attempt) => ({ done: !(await checkFn(attempt)) }),
    `${description} deletion`,
    options,
  );
}
