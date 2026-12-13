import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
import { GetParameterCommand, SSMClient } from "@aws-sdk/client-ssm";
import { licenseFailureDetails } from "../lib/license-errors.ts";
import { LicenseStore, change, type Saved } from "../lib/license-store.ts";
import { licensing } from "../lib/licensing-aws.ts";
import { reconcileBillingAccounts } from "../lib/stripe-aws.ts";
import type { ReconcileSummary } from "../lib/stripe-types.ts";

export const DEFAULT_RECONCILE_MAX_AGE_MS = 15 * 60_000;
export const DEFAULT_RECONCILE_STALE_AGE_MS = 30 * 60_000;
export const INCIDENT_PK = "license-monitor";
export const INCIDENT_SK = "incident";

const SECRET_CACHE_TTL_MS = 60_000;
const NEGATIVE_BACKOFF_MS = 5_000;
const VALID_SYNTHETIC_KEY = /^[A-Za-z0-9_.-]{20,512}$/;

export type LicenseMonitorSignal =
  | "pairing_cleanup_failed"
  | "billing_reconciliation_failed"
  | "billing_reconciliation_failures"
  | "billing_reconciliation_stale"
  | "synthetic_license_failed";

export type LicenseMonitorIncident = {
  status: "healthy" | "outage";
  startedAt: number | null;
  lastRecoveredAt: number | null;
  lastCheckedAt: number;
  consecutiveFailures: number;
  activeSignals: LicenseMonitorSignal[];
};

// An existing record may still have the status used while retrying recovery mail.
type StoredMonitorIncident = Omit<LicenseMonitorIncident, "status"> & {
  status: LicenseMonitorIncident["status"] | "recovering";
};

export type SyntheticProbeResult = { ok: true } | { ok: false; reason: string };

export type LicenseMaintenanceDeps = {
  cleanup: () => Promise<{ processed: number; deferred: number }>;
  reconcile: () => Promise<ReconcileSummary>;
  probeSyntheticLicense: () => Promise<SyntheticProbeResult>;
  getIncident: () => Promise<Saved<StoredMonitorIncident> | null>;
  saveIncident: (
    next: LicenseMonitorIncident,
    previous: Saved<StoredMonitorIncident> | null,
  ) => Promise<void>;
  now?: () => number;
  reconcileStaleAgeMs?: number;
};

export type LicenseMaintenanceRunResult = {
  incident: LicenseMonitorIncident;
  cleanupResult: { processed: number; deferred: number } | null;
  reconcileSummary: ReconcileSummary | null;
  syntheticResult: SyntheticProbeResult;
};

type CachedSyntheticKey = {
  parameter: string;
  region: string;
  value: string;
  until: number;
};

let syntheticKeyCache: CachedSyntheticKey | undefined;
let syntheticKeyUnavailableUntil = 0;
let syntheticKeyLoading: Promise<string> | undefined;

export function resetSyntheticKeyCache() {
  syntheticKeyCache = undefined;
  syntheticKeyUnavailableUntil = 0;
  syntheticKeyLoading = undefined;
}

function isLoopbackHost(hostname: string): boolean {
  return (
    hostname === "127.0.0.1" || hostname === "localhost" || hostname === "::1"
  );
}

function parseMonitorUrl(raw: string | undefined): URL | null {
  if (!raw) return null;
  try {
    const parsed = new URL(raw);
    if (
      parsed.protocol === "https:" ||
      (parsed.protocol === "http:" && isLoopbackHost(parsed.hostname))
    ) {
      return parsed;
    }
    return null;
  } catch {
    return null;
  }
}

export async function loadSyntheticLicenseKey(options?: {
  directKey?: string;
  parameter?: string;
  region?: string;
  ssmClient?: SSMClient;
  now?: () => number;
}): Promise<string> {
  const direct = options?.directKey ?? process.env.MAR_SYNTHETIC_LICENSE_KEY;
  if (direct) {
    if (!VALID_SYNTHETIC_KEY.test(direct)) {
      throw new Error("Configured MAR_SYNTHETIC_LICENSE_KEY is invalid.");
    }
    return direct;
  }
  const parameter =
    options?.parameter ?? process.env.MAR_SYNTHETIC_LICENSE_KEY_PARAMETER;
  const region = options?.region ?? process.env.MAR_AWS_REGION;
  if (!parameter?.startsWith("/") || !region) {
    throw new Error("Synthetic license key parameter is not configured.");
  }
  const now = (options?.now ?? Date.now)();
  if (
    !options?.ssmClient &&
    syntheticKeyCache &&
    syntheticKeyCache.parameter === parameter &&
    syntheticKeyCache.region === region &&
    syntheticKeyCache.until > now
  ) {
    return syntheticKeyCache.value;
  }
  if (!options?.ssmClient && now < syntheticKeyUnavailableUntil) {
    throw new Error("Synthetic license key is temporarily unavailable.");
  }

  const load = async () => {
    const ownClient = !options?.ssmClient;
    const client =
      options?.ssmClient ??
      new SSMClient({
        region,
        maxAttempts: 2,
        requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
      });
    let operation = "read_parameter";
    try {
      const result = await client.send(
        new GetParameterCommand({
          Name: parameter,
          WithDecryption: true,
        }),
      );
      operation = "validate_parameter";
      const value = result.Parameter?.Value;
      if (
        result.Parameter?.Type !== "SecureString" ||
        !value ||
        !VALID_SYNTHETIC_KEY.test(value)
      ) {
        throw new Error("Synthetic license key SSM parameter is invalid.");
      }
      return value;
    } catch (error) {
      console.error(
        JSON.stringify({
          level: "error",
          event: "synthetic_license_key_load_failed",
          operation,
          ...licenseFailureDetails(error),
        }),
      );
      throw new Error("Synthetic license key parameter is unavailable.");
    } finally {
      if (ownClient) client.destroy();
    }
  };

  if (options?.ssmClient) {
    return load();
  }

  syntheticKeyLoading ??= load()
    .then((value) => {
      syntheticKeyCache = {
        parameter,
        region,
        value,
        until: (options?.now ?? Date.now)() + SECRET_CACHE_TTL_MS,
      };
      return value;
    })
    .catch((error) => {
      syntheticKeyUnavailableUntil =
        (options?.now ?? Date.now)() + NEGATIVE_BACKOFF_MS;
      throw error;
    })
    .finally(() => {
      syntheticKeyLoading = undefined;
    });
  return syntheticKeyLoading;
}

export async function probeSyntheticLicense(options?: {
  monitorUrl?: string;
  expectedAccountId?: string;
  getKey?: () => Promise<string>;
  fetchImpl?: typeof fetch;
}): Promise<SyntheticProbeResult> {
  const baseUrl = parseMonitorUrl(
    options?.monitorUrl ?? process.env.MAR_LICENSE_MONITOR_URL,
  );
  if (!baseUrl) {
    return { ok: false, reason: "monitor_not_configured" };
  }

  let key: string;
  try {
    key = await (options?.getKey ?? (() => loadSyntheticLicenseKey()))();
  } catch {
    return { ok: false, reason: "synthetic_key_unavailable" };
  }

  const endpoint = new URL("/api/license", baseUrl).toString();
  let response: Response;
  try {
    response = await (options?.fetchImpl ?? fetch)(endpoint, {
      method: "GET",
      headers: {
        Authorization: `Bearer ${key}`,
        "User-Agent": "MultiAgentReviewer-SyntheticMonitor/1.0",
      },
      cache: "no-store",
      redirect: "error",
      signal: AbortSignal.timeout(10_000),
    });
  } catch {
    return { ok: false, reason: "probe_request_failed" };
  }

  if (response.status !== 200) {
    return { ok: false, reason: `unexpected_status_${response.status}` };
  }
  const cacheControl = response.headers.get("cache-control")?.toLowerCase();
  if (!cacheControl || !cacheControl.includes("no-store")) {
    return { ok: false, reason: "missing_no_store" };
  }

  let body: unknown;
  try {
    body = await response.json();
  } catch {
    return { ok: false, reason: "invalid_json" };
  }

  if (!body || typeof body !== "object" || Array.isArray(body)) {
    return { ok: false, reason: "invalid_license_shape" };
  }

  const record = body as Record<string, unknown>;
  const keys = Object.keys(record).sort();
  if (
    keys.length !== 3 ||
    keys[0] !== "account_id" ||
    keys[1] !== "status" ||
    keys[2] !== "use" ||
    typeof record.account_id !== "string" ||
    record.account_id.length === 0 ||
    record.use !== "commercial" ||
    record.status !== "trial_not_started"
  ) {
    return { ok: false, reason: "invalid_license_shape" };
  }

  const expectedAccountId =
    options?.expectedAccountId ?? process.env.MAR_SYNTHETIC_LICENSE_ACCOUNT_ID;
  if (expectedAccountId && record.account_id !== expectedAccountId) {
    return { ok: false, reason: "account_mismatch" };
  }

  return { ok: true };
}

export async function runLicenseMaintenance(
  deps: LicenseMaintenanceDeps,
): Promise<LicenseMaintenanceRunResult> {
  const now = (deps.now ?? Date.now)();
  const reconcileStaleAgeMs =
    deps.reconcileStaleAgeMs ?? DEFAULT_RECONCILE_STALE_AGE_MS;

  const [cleanupSettled, reconcileSettled, syntheticSettled] =
    await Promise.allSettled([
      deps.cleanup(),
      deps.reconcile(),
      deps.probeSyntheticLicense(),
    ]);

  const activeSignals: LicenseMonitorSignal[] = [];
  let cleanupResult: { processed: number; deferred: number } | null = null;
  if (cleanupSettled.status === "fulfilled") {
    cleanupResult = cleanupSettled.value;
  } else {
    activeSignals.push("pairing_cleanup_failed");
    console.error(
      JSON.stringify({
        level: "error",
        event: "license_monitor_phase_failed",
        phase: "pairing_cleanup",
        ...licenseFailureDetails(cleanupSettled.reason),
      }),
    );
  }

  let reconcileSummary: ReconcileSummary | null = null;
  if (reconcileSettled.status === "fulfilled") {
    reconcileSummary = reconcileSettled.value;
    if (reconcileSummary.failures.length > 0) {
      activeSignals.push("billing_reconciliation_failures");
    }
    if (
      reconcileSummary.oldestReconciledAgeMs !== null &&
      reconcileSummary.oldestReconciledAgeMs > reconcileStaleAgeMs
    ) {
      activeSignals.push("billing_reconciliation_stale");
    }
  } else {
    activeSignals.push("billing_reconciliation_failed");
    console.error(
      JSON.stringify({
        level: "error",
        event: "license_monitor_phase_failed",
        phase: "billing_reconciliation",
        ...licenseFailureDetails(reconcileSettled.reason),
      }),
    );
  }

  let syntheticResult: SyntheticProbeResult;
  if (syntheticSettled.status === "fulfilled") {
    syntheticResult = syntheticSettled.value;
    if (!syntheticResult.ok) {
      activeSignals.push("synthetic_license_failed");
    }
  } else {
    syntheticResult = { ok: false, reason: "probe_threw" };
    activeSignals.push("synthetic_license_failed");
    console.error(
      JSON.stringify({
        level: "error",
        event: "license_monitor_phase_failed",
        phase: "synthetic_probe",
        ...licenseFailureDetails(syntheticSettled.reason),
      }),
    );
  }

  let previous: Saved<StoredMonitorIncident> | null;
  try {
    previous = await deps.getIncident();
  } catch (error) {
    console.error(
      JSON.stringify({
        level: "error",
        event: "license_monitor_state_read_failed",
        ...licenseFailureDetails(error),
      }),
    );
    throw error;
  }

  const lastIncident = previous?.data;
  const ongoingOutage = lastIncident?.status === "outage" ? lastIncident : null;
  const outage = activeSignals.length > 0;
  const incident: LicenseMonitorIncident = {
    status: outage ? "outage" : "healthy",
    startedAt: outage
      ? (ongoingOutage?.startedAt ?? now)
      : (lastIncident?.startedAt ?? null),
    lastRecoveredAt:
      !outage && ongoingOutage ? now : (lastIncident?.lastRecoveredAt ?? null),
    lastCheckedAt: now,
    consecutiveFailures: outage
      ? (ongoingOutage?.consecutiveFailures ?? 0) + 1
      : 0,
    activeSignals,
  };
  await deps.saveIncident(incident, previous);

  return { incident, cleanupResult, reconcileSummary, syntheticResult };
}

let workerClient: { key: string; db: DynamoDBClient } | undefined;

function getWorkerClient(region: string): DynamoDBClient {
  const key = JSON.stringify([
    region,
    process.env.AWS_ENDPOINT_URL ?? "",
    process.env.AWS_ENDPOINT_URL_DYNAMODB ?? "",
  ]);
  if (!workerClient || workerClient.key !== key) {
    workerClient = {
      key,
      db: new DynamoDBClient({
        region,
        maxAttempts: 2,
        requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
      }),
    };
  }
  return workerClient.db;
}

function parseReconcileStaleAgeMs(): number {
  const raw =
    process.env.MAR_RECONCILE_STALE_AGE_MS ??
    process.env.MAR_RECONCILE_ALERT_AGE_MS;
  if (!raw) return DEFAULT_RECONCILE_STALE_AGE_MS;
  const parsed = Number(raw);
  return Number.isSafeInteger(parsed) && parsed > 0
    ? parsed
    : DEFAULT_RECONCILE_STALE_AGE_MS;
}

export async function handler() {
  const region = process.env.MAR_AWS_REGION;
  const table = process.env.MAR_ACCOUNT_TABLE;
  if (!region || !table) {
    throw new Error("License maintenance storage is not configured.");
  }
  const store = new LicenseStore(getWorkerClient(region), table);

  try {
    const result = await runLicenseMaintenance({
      cleanup: async () => (await licensing()).cleanup(),
      reconcile: () =>
        reconcileBillingAccounts({ maxAgeMs: DEFAULT_RECONCILE_MAX_AGE_MS }),
      probeSyntheticLicense: () => probeSyntheticLicense(),
      getIncident: () =>
        store.get<StoredMonitorIncident>(INCIDENT_PK, INCIDENT_SK),
      saveIncident: (next, previous) => {
        const data = {
          ...next,
          // The previous worker expects explicit defaults after a rollback.
          firstEmailSentAt: null,
          lastReminderSentAt: null,
          reminderCount: 0,
          lastAlertError: null,
        };
        return store.save([change(INCIDENT_PK, data, previous, INCIDENT_SK)]);
      },
      reconcileStaleAgeMs: parseReconcileStaleAgeMs(),
    });

    const summary = {
      status: result.incident.status,
      active_signals: result.incident.activeSignals,
      cleanup: result.cleanupResult,
      reconcile: result.reconcileSummary
        ? {
            checked: result.reconcileSummary.checked,
            updated: result.reconcileSummary.updated,
            failures: result.reconcileSummary.failures.length,
            oldest_reconciled_age_ms:
              result.reconcileSummary.oldestReconciledAgeMs,
          }
        : null,
      synthetic: result.syntheticResult,
    };

    if (result.incident.activeSignals.length > 0) {
      console.error(
        JSON.stringify({
          level: "error",
          event: "license_maintenance_failed",
          ...summary,
        }),
      );
      throw new Error(
        "Licensing maintenance failed; retained jobs will be retried.",
      );
    }

    console.info(
      JSON.stringify({ event: "license_maintenance_completed", ...summary }),
    );
    return result.cleanupResult ?? { processed: 0, deferred: 0 };
  } catch (error) {
    if (!(
      error instanceof Error &&
      error.message ===
        "Licensing maintenance failed; retained jobs will be retried."
    )) {
      console.error(
        JSON.stringify({
          level: "error",
          event: "license_maintenance_failed",
          ...licenseFailureDetails(error),
        }),
      );
    }
    throw new Error(
      "Licensing maintenance failed; retained jobs will be retried.",
    );
  }
}
