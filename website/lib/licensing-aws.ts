import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
import { KMSClient, EncryptCommand, DecryptCommand } from "@aws-sdk/client-kms";
import { authenticationConfigured } from "./auth.ts";
import { accountStore } from "./account-store.ts";
import { LicenseStore } from "./license-store.ts";
import { captureServerConversion } from "./server-analytics.ts";
import { billingLicenseForAccount } from "./stripe-aws.ts";
import {
  Licensing,
  scopes,
  type Keys,
  type Link,
  type ProviderKey,
} from "./licensing.ts";

class ClerkFailure extends Error {
  readonly status: number;
  readonly codes: string[];
  readonly operation: string;
  constructor(status: number, codes: string[], operation: string) {
    super("The Clerk key operation failed.");
    this.name = "ClerkFailure";
    this.status = status;
    this.codes = codes;
    this.operation = operation;
  }
}
export class ClerkKeys implements Keys {
  private readonly secret: string;
  constructor(secret: string) {
    this.secret = secret;
  }
  private async call(
    path: string,
    method = "GET",
    value?: unknown,
    signal = AbortSignal.timeout(12_000),
  ) {
    const response = await fetch(`https://api.clerk.com/v1${path}`, {
      method,
      headers: {
        Authorization: `Bearer ${this.secret}`,
        "Content-Type": "application/json",
        "User-Agent": "MultiAgentReviewer-Licensing/1.0",
      },
      ...(value === undefined ? {} : { body: JSON.stringify(value) }),
      cache: "no-store",
      redirect: "error",
      signal,
    });
    const route = path.split("?")[0];
    const operation =
      method +
      " " +
      (route === "/api_keys/verify"
        ? route
        : route.replace(/\/api_keys\/[^/]+/g, "/api_keys/:key"));
    let data;
    try {
      data = await response.json();
    } catch {
      // Gateway and provider HTML error pages still carry useful HTTP context.
      // Never retain or log their body, which can contain private input.
      throw new ClerkFailure(response.status, ["invalid_response"], operation);
    }
    if (!response.ok)
      throw new ClerkFailure(
        response.status,
        Array.isArray(data?.errors)
          ? data.errors.flatMap((error: { code?: unknown } | null) =>
              typeof error?.code === "string" ? [error.code] : [],
            )
          : [],
        operation,
      );
    return data;
  }
  private key(value: Record<string, unknown>): ProviderKey {
    if (
      typeof value.id !== "string" ||
      typeof value.subject !== "string" ||
      !Array.isArray(value.scopes) ||
      value.scopes.some((scope) => typeof scope !== "string") ||
      typeof value.revoked !== "boolean" ||
      typeof value.expired !== "boolean" ||
      (value.claims !== null &&
        (typeof value.claims !== "object" || Array.isArray(value.claims)))
    )
      throw new Error("Clerk returned an invalid key resource.");
    return {
      id: value.id,
      subject: value.subject,
      scopes: value.scopes as string[],
      claims: (value.claims ?? {}) as Record<string, unknown>,
      revoked: value.revoked,
      expired: value.expired,
      expiration:
        value.expiration === null
          ? null
          : typeof value.expiration === "number"
            ? value.expiration
            : undefined,
      ...(typeof value.secret === "string" ? { secret: value.secret } : {}),
    };
  }
  async create(link: Link) {
    const key = this.key(
      await this.call("/api_keys", "POST", {
        // Clerk names are unique for a subject, including retired keys.
        // Reconnect must create its candidate while retaining the old key.
        name: `MAR installation ${link.id}`,
        subject: link.owner,
        scopes,
        claims: {
          mar_account_id: link.account,
          mar_installation_id: link.installation,
          mar_link_id: link.id,
        },
        // MAR enforces the short pairing deadline and revokes unused keys.
        // Clerk cannot reliably clear a finite expiry on an existing key.
        seconds_until_expiration: null,
      }),
    );
    if (key.expiration !== null || key.revoked || key.expired)
      throw new Error("Clerk did not create a lasting installation key.");
    return key;
  }
  async verify(secret: string) {
    return this.key(await this.call("/api_keys/verify", "POST", { secret }));
  }
  async get(id: string, signal?: AbortSignal) {
    try {
      return this.key(
        await this.call(
          `/api_keys/${encodeURIComponent(id)}`,
          "GET",
          undefined,
          signal,
        ),
      );
    } catch (failure) {
      if (failure instanceof ClerkFailure && failure.status === 404)
        return null;
      throw failure;
    }
  }
  async list(owner: string) {
    const keys: ProviderKey[] = [],
      signal = AbortSignal.timeout(12_000);
    for (let offset = 0; ; offset += 100) {
      const result = await this.call(
        `/api_keys?subject=${encodeURIComponent(owner)}&include_invalid=true&limit=100&offset=${offset}`,
        "GET",
        undefined,
        signal,
      );
      if (
        !Array.isArray(result.data) ||
        !Number.isSafeInteger(result.total_count)
      )
        throw new Error("Clerk returned an invalid key list.");
      keys.push(
        ...result.data.map((key: Record<string, unknown>) => this.key(key)),
      );
      if (keys.length >= result.total_count) return keys;
      if (result.data.length === 0)
        throw new Error("Clerk key pagination ended prematurely.");
    }
  }
  async revoke(id: string) {
    const signal = AbortSignal.timeout(12_000);
    const current = await this.get(id, signal);
    if (!current || current.revoked) return;
    const result = this.key(
      await this.call(
        `/api_keys/${encodeURIComponent(id)}/revoke`,
        "POST",
        {
          revocation_reason: "MAR connection retired",
        },
        signal,
      ),
    );
    if (!result.revoked)
      throw new Error("Clerk did not revoke the retired key.");
  }
}

let awsClients:
  | {
      key: string;
      db: DynamoDBClient;
      kms: KMSClient;
    }
  | undefined;

function clients(region: string) {
  const key = JSON.stringify([
    region,
    process.env.AWS_ENDPOINT_URL ?? "",
    process.env.AWS_ENDPOINT_URL_DYNAMODB ?? "",
    process.env.AWS_ENDPOINT_URL_KMS ?? "",
  ]);
  if (!awsClients || awsClients.key !== key) {
    const options = {
      region,
      maxAttempts: 2,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    };
    awsClients = {
      key,
      db: new DynamoDBClient(options),
      kms: new KMSClient(options),
    };
  }
  return awsClients;
}

let service: { key: string; value: Licensing } | undefined;
export async function licensing() {
  if (!(await authenticationConfigured()))
    throw new Error("Website authentication is unavailable.");
  const region = process.env.MAR_AWS_REGION,
    table = process.env.MAR_ACCOUNT_TABLE,
    keyId = process.env.MAR_LICENSE_DELIVERY_KEY;
  if (!region || !table || !keyId)
    throw new Error("Installation licensing is not configured.");
  const aws = clients(region);
  const key = JSON.stringify([
    aws.key,
    table,
    keyId,
    process.env.CLERK_SECRET_KEY ?? "",
  ]);
  if (service && service.key === key) return service.value;
  const kms = aws.kms;
  service = {
    key,
    value: new Licensing({
      store: new LicenseStore(aws.db, table),
      keys: new ClerkKeys(process.env.CLERK_SECRET_KEY!),
      delivery: {
        async encrypt(secret, link) {
          const result = await kms.send(
            new EncryptCommand({
              KeyId: keyId,
              Plaintext: Buffer.from(secret),
              EncryptionContext: { purpose: "mar-installation-delivery", link },
            }),
          );
          if (!result.CiphertextBlob)
            throw new Error("KMS did not encrypt installation delivery.");
          return Buffer.from(result.CiphertextBlob).toString("base64");
        },
        async decrypt(encrypted, link) {
          const result = await kms.send(
            new DecryptCommand({
              KeyId: keyId,
              CiphertextBlob: Buffer.from(encrypted, "base64"),
              EncryptionContext: { purpose: "mar-installation-delivery", link },
            }),
          );
          if (!result.Plaintext)
            throw new Error("KMS did not decrypt installation delivery.");
          return Buffer.from(result.Plaintext).toString();
        },
      },
      account: (id) => accountStore().account(id),
      billing: billingLicenseForAccount,
      onTrialStarted: (accountId) =>
        captureServerConversion("commercial_trial_started", accountId, (id) =>
          accountStore().getAcquisition(id),
        ),
      now: Date.now,
      origin: "https://multiagentreviewer.com",
    }),
  };
  return service.value;
}

let renewals:
  | {
      key: string;
      value: import("./download-renewal.ts").DownloadRenewals;
    }
  | undefined;

// Same KMS key, separate encryption context and no Clerk key operations.
export async function downloadRenewals() {
  const region = process.env.MAR_AWS_REGION,
    table = process.env.MAR_ACCOUNT_TABLE,
    keyId = process.env.MAR_LICENSE_DELIVERY_KEY;
  if (!region || !table || !keyId)
    throw new Error("Download renewal is not configured.");
  const aws = clients(region);
  const key = JSON.stringify([
    aws.key,
    table,
    keyId,
    process.env.MAR_INSTALLATION_BUCKET ?? "",
    process.env.AWS_ENDPOINT_URL_SSM ?? "",
    process.env.AWS_ENDPOINT_URL_S3 ?? "",
  ]);
  if (renewals && renewals.key === key) return renewals.value;
  const { DownloadRenewals } = await import("./download-renewal.ts");
  const { installationDownloads } =
    await import("./installation-downloads-aws.ts");
  const kms = aws.kms;
  renewals = {
    key,
    value: new DownloadRenewals(
      new LicenseStore(aws.db, table),
      installationDownloads(),
      {
        async encrypt(secret, request) {
          const result = await kms.send(
            new EncryptCommand({
              KeyId: keyId,
              Plaintext: Buffer.from(secret),
              EncryptionContext: { purpose: "mar-download-renewal", request },
            }),
          );
          if (!result.CiphertextBlob)
            throw new Error("Download delivery encryption failed.");
          return Buffer.from(result.CiphertextBlob).toString("base64");
        },
        async decrypt(secret, request) {
          const result = await kms.send(
            new DecryptCommand({
              KeyId: keyId,
              CiphertextBlob: Buffer.from(secret, "base64"),
              EncryptionContext: { purpose: "mar-download-renewal", request },
            }),
          );
          if (!result.Plaintext)
            throw new Error("Download delivery decryption failed.");
          return Buffer.from(result.Plaintext).toString();
        },
      },
    ),
  };
  return renewals.value;
}
