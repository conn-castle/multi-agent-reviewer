import { DynamoDBClient } from "@aws-sdk/client-dynamodb";
import { SESv2Client, SendEmailCommand } from "@aws-sdk/client-sesv2";
import { GetParameterCommand, SSMClient } from "@aws-sdk/client-ssm";
import { licenseFailureDetails } from "../lib/license-errors.ts";
import { LicenseStore, change, type Saved } from "../lib/license-store.ts";
import { licensing } from "../lib/licensing-aws.ts";
import { reconcileBillingAccounts } from "../lib/stripe-aws.ts";
import type { ReconcileSummary } from "../lib/stripe-types.ts";

export const DEFAULT_RECONCILE_MAX_AGE_MS = 15 * 60_000;
export const DEFAULT_RECONCILE_ALERT_AGE_MS = 30 * 60_000;
export const DEFAULT_REMINDER_INTERVAL_MS = 6 * 3_600_000;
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
  status: "healthy" | "outage" | "recovering";
  startedAt: number | null;
  firstEmailSentAt: number | null;
  lastReminderSentAt: number | null;
  lastRecoveredAt: number | null;
  lastCheckedAt: number;
  reminderCount: number;
  consecutiveFailures: number;
  activeSignals: LicenseMonitorSignal[];
  lastAlertError: string | null;
};

export type LicenseMonitorAlert = {
  kind: "outage" | "reminder" | "recovery";
  incident: LicenseMonitorIncident;
  cleanupOk: boolean;
  reconcileSummary: ReconcileSummary | null;
  syntheticOk: boolean;
  syntheticReason: string | null;
  checkedAt: number;
};

export type SyntheticProbeResult = { ok: true } | { ok: false; reason: string };

export type LicenseMaintenanceDeps = {
  cleanup: () => Promise<{ processed: number; deferred: number }>;
  reconcile: () => Promise<ReconcileSummary>;
  probeSyntheticLicense: () => Promise<SyntheticProbeResult>;
  getIncident: () => Promise<Saved<LicenseMonitorIncident> | null>;
  saveIncident: (
    next: LicenseMonitorIncident,
    previous: Saved<LicenseMonitorIncident> | null,
  ) => Promise<void>;
  sendAlert: (alert: LicenseMonitorAlert) => Promise<void>;
  now?: () => number;
  reconcileAlertAgeMs?: number;
  reminderIntervalMs?: number;
};

export type LicenseMaintenanceRunResult = {
  incident: LicenseMonitorIncident;
  cleanupResult: { processed: number; deferred: number } | null;
  reconcileSummary: ReconcileSummary | null;
  syntheticResult: SyntheticProbeResult;
  alertSent: "outage" | "reminder" | "recovery" | null;
  sesFailed: boolean;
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

function sanitizedErrorName(error: unknown): string {
  const name = error instanceof Error ? error.name : "UnknownError";
  return /^[A-Za-z0-9_.:/ -]{1,100}$/.test(name) ? name : "UnknownError";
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

export function formatMonitorAlertEmail(alert: LicenseMonitorAlert): {
  subject: string;
  text: string;
} {
  const iso = (value: number | null) =>
    value === null ? "none" : new Date(value).toISOString();
  const subject =
    alert.kind === "recovery"
      ? "[MAR Alert] Licensing & billing monitor recovered"
      : alert.kind === "reminder"
        ? `[MAR Alert] Ongoing licensing & billing outage (reminder #${alert.incident.reminderCount + 1})`
        : "[MAR Alert] Licensing & billing monitor outage detected";

  const lines = [
    `Event: ${alert.kind}`,
    `Checked at: ${iso(alert.checkedAt)}`,
    `Outage started at: ${iso(alert.incident.startedAt)}`,
    `First alert sent at: ${iso(alert.incident.firstEmailSentAt)}`,
    `Last recovered at: ${iso(alert.incident.lastRecoveredAt)}`,
    `Consecutive failures: ${alert.incident.consecutiveFailures}`,
    `Reminder count: ${alert.incident.reminderCount}`,
    `Active signals: ${alert.incident.activeSignals.length > 0 ? alert.incident.activeSignals.join(", ") : "none"}`,
    `Pairing cleanup: ${alert.cleanupOk ? "ok" : "failed"}`,
    alert.reconcileSummary
      ? `Billing reconciliation: checked=${alert.reconcileSummary.checked}, updated=${alert.reconcileSummary.updated}, failures=${alert.reconcileSummary.failures.length}, oldest_age_ms=${alert.reconcileSummary.oldestReconciledAgeMs ?? "none"}`
      : "Billing reconciliation: failed",
    alert.syntheticOk
      ? "Synthetic license probe: ok"
      : `Synthetic license probe: failed (${alert.syntheticReason ?? "unknown"})`,
  ];

  return { subject, text: lines.join("\n") };
}

export async function sendMonitorSesAlert(params: {
  region: string;
  from: string;
  to: string;
  alert: LicenseMonitorAlert;
  sesClient?: SESv2Client;
}): Promise<void> {
  const { subject, text } = formatMonitorAlertEmail(params.alert);
  const ownClient = !params.sesClient;
  const client =
    params.sesClient ??
    new SESv2Client({
      region: params.region,
      maxAttempts: 1,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    });
  try {
    await client.send(
      new SendEmailCommand({
        FromEmailAddress: params.from,
        Destination: { ToAddresses: [params.to] },
        Content: {
          Simple: {
            Subject: { Charset: "UTF-8", Data: subject },
            Body: { Text: { Charset: "UTF-8", Data: text } },
          },
        },
      }),
    );
  } finally {
    if (ownClient) client.destroy();
  }
}

export function evaluateIncidentTransition(params: {
  previous: LicenseMonitorIncident | null;
  activeSignals: LicenseMonitorSignal[];
  now: number;
  reminderIntervalMs?: number;
}): {
  baseIncident: LicenseMonitorIncident;
  dueAlertKind: "outage" | "reminder" | "recovery" | null;
} {
  const {
    previous,
    activeSignals,
    now,
    reminderIntervalMs = DEFAULT_REMINDER_INTERVAL_MS,
  } = params;

  if (activeSignals.length > 0) {
    const isNewOutage = !previous || previous.status === "healthy";
    const startedAt = isNewOutage ? now : (previous.startedAt ?? now);
    const firstEmailSentAt = isNewOutage ? null : previous.firstEmailSentAt;
    const lastReminderSentAt = isNewOutage ? null : previous.lastReminderSentAt;
    const reminderCount = isNewOutage ? 0 : previous.reminderCount;
    const consecutiveFailures = isNewOutage
      ? 1
      : previous.consecutiveFailures + 1;

    const baseIncident: LicenseMonitorIncident = {
      status: "outage",
      startedAt,
      firstEmailSentAt,
      lastReminderSentAt,
      lastRecoveredAt: previous?.lastRecoveredAt ?? null,
      lastCheckedAt: now,
      reminderCount,
      consecutiveFailures,
      activeSignals,
      lastAlertError: previous?.lastAlertError ?? null,
    };

    const shouldSend =
      firstEmailSentAt === null ||
      lastReminderSentAt === null ||
      now - lastReminderSentAt >= reminderIntervalMs;

    return {
      baseIncident,
      dueAlertKind: shouldSend
        ? firstEmailSentAt === null
          ? "outage"
          : "reminder"
        : null,
    };
  }

  if (
    previous &&
    (previous.status === "outage" || previous.status === "recovering")
  ) {
    if (previous.firstEmailSentAt !== null) {
      return {
        baseIncident: {
          ...previous,
          status: "recovering",
          lastCheckedAt: now,
          activeSignals: [],
        },
        dueAlertKind: "recovery",
      };
    }
    return {
      baseIncident: {
        status: "healthy",
        startedAt: previous.startedAt,
        firstEmailSentAt: null,
        lastReminderSentAt: null,
        lastRecoveredAt: now,
        lastCheckedAt: now,
        reminderCount: 0,
        consecutiveFailures: 0,
        activeSignals: [],
        lastAlertError: null,
      },
      dueAlertKind: null,
    };
  }

  return {
    baseIncident: {
      status: "healthy",
      startedAt: previous?.startedAt ?? null,
      firstEmailSentAt: previous?.firstEmailSentAt ?? null,
      lastReminderSentAt: previous?.lastReminderSentAt ?? null,
      lastRecoveredAt: previous?.lastRecoveredAt ?? null,
      lastCheckedAt: now,
      reminderCount: previous?.reminderCount ?? 0,
      consecutiveFailures: 0,
      activeSignals: [],
      lastAlertError: null,
    },
    dueAlertKind: null,
  };
}

export async function runLicenseMaintenance(
  deps: LicenseMaintenanceDeps,
): Promise<LicenseMaintenanceRunResult> {
  const now = (deps.now ?? Date.now)();
  const reconcileAlertAgeMs =
    deps.reconcileAlertAgeMs ?? DEFAULT_RECONCILE_ALERT_AGE_MS;
  const reminderIntervalMs =
    deps.reminderIntervalMs ?? DEFAULT_REMINDER_INTERVAL_MS;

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
      reconcileSummary.oldestReconciledAgeMs > reconcileAlertAgeMs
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

  let previous: Saved<LicenseMonitorIncident> | null = null;
  let incidentReadError: unknown = null;
  try {
    previous = await deps.getIncident();
  } catch (error) {
    incidentReadError = error;
    console.error(
      JSON.stringify({
        level: "error",
        event: "license_monitor_state_read_failed",
        ...licenseFailureDetails(error),
      }),
    );
  }
  const { baseIncident, dueAlertKind } = evaluateIncidentTransition({
    previous: previous?.data ?? null,
    activeSignals,
    now,
    reminderIntervalMs,
  });

  let nextIncident: LicenseMonitorIncident = baseIncident;
  let alertSent: "outage" | "reminder" | "recovery" | null = null;
  let sesFailed = false;

  if (dueAlertKind) {
    try {
      await deps.sendAlert({
        kind: dueAlertKind,
        incident: baseIncident,
        cleanupOk: cleanupResult !== null,
        reconcileSummary,
        syntheticOk: syntheticResult.ok,
        syntheticReason: syntheticResult.ok ? null : syntheticResult.reason,
        checkedAt: now,
      });
      alertSent = dueAlertKind;
      if (dueAlertKind === "recovery") {
        nextIncident = {
          ...baseIncident,
          status: "healthy",
          lastRecoveredAt: now,
          consecutiveFailures: 0,
          activeSignals: [],
          lastAlertError: null,
        };
      } else {
        nextIncident = {
          ...baseIncident,
          firstEmailSentAt: baseIncident.firstEmailSentAt ?? now,
          lastReminderSentAt: now,
          reminderCount: baseIncident.reminderCount + 1,
          lastAlertError: null,
        };
      }
    } catch (error) {
      sesFailed = true;
      nextIncident = {
        ...baseIncident,
        lastAlertError: sanitizedErrorName(error),
      };
      console.error(
        JSON.stringify({
          level: "error",
          event: "license_monitor_ses_alert_failed",
          alert_kind: dueAlertKind,
          ...licenseFailureDetails(error),
        }),
      );
    }
  }

  if (incidentReadError) {
    throw incidentReadError;
  }

  await deps.saveIncident(nextIncident, previous);

  return {
    incident: nextIncident,
    cleanupResult,
    reconcileSummary,
    syntheticResult,
    alertSent,
    sesFailed,
  };
}

let workerClients:
  | {
      key: string;
      db: DynamoDBClient;
      ses: SESv2Client;
    }
  | undefined;

function getWorkerClients(region: string) {
  const key = JSON.stringify([
    region,
    process.env.AWS_ENDPOINT_URL ?? "",
    process.env.AWS_ENDPOINT_URL_DYNAMODB ?? "",
    process.env.AWS_ENDPOINT_URL_SESV2 ?? "",
  ]);
  if (!workerClients || workerClients.key !== key) {
    const options = {
      region,
      maxAttempts: 2,
      requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
    };
    workerClients = {
      key,
      db: new DynamoDBClient(options),
      ses: new SESv2Client({ ...options, maxAttempts: 1 }),
    };
  }
  return workerClients;
}

function parseAlertAgeMs(): number {
  const raw = process.env.MAR_RECONCILE_ALERT_AGE_MS;
  if (!raw) return DEFAULT_RECONCILE_ALERT_AGE_MS;
  const parsed = Number(raw);
  return Number.isSafeInteger(parsed) && parsed > 0
    ? parsed
    : DEFAULT_RECONCILE_ALERT_AGE_MS;
}

export async function handler() {
  const region = process.env.MAR_AWS_REGION;
  const table = process.env.MAR_ACCOUNT_TABLE;
  if (!region || !table) {
    throw new Error("License maintenance storage is not configured.");
  }
  const { db, ses } = getWorkerClients(region);
  const store = new LicenseStore(db, table);

  try {
    const result = await runLicenseMaintenance({
      cleanup: async () => (await licensing()).cleanup(),
      reconcile: () =>
        reconcileBillingAccounts({ maxAgeMs: DEFAULT_RECONCILE_MAX_AGE_MS }),
      probeSyntheticLicense: () => probeSyntheticLicense(),
      getIncident: () =>
        store.get<LicenseMonitorIncident>(INCIDENT_PK, INCIDENT_SK),
      saveIncident: (next, previous) =>
        store.save([change(INCIDENT_PK, next, previous, INCIDENT_SK)]),
      sendAlert: async (alert) => {
        const from = process.env.MAR_ALERT_FROM ?? process.env.MAR_CONTACT_FROM;
        const to = process.env.MAR_ALERT_TO ?? process.env.MAR_CONTACT_TO;
        if (!from || !to) {
          throw new Error(
            "License monitor alert addresses are not configured.",
          );
        }
        await sendMonitorSesAlert({
          region,
          from,
          to,
          alert,
          sesClient: ses,
        });
      },
      reconcileAlertAgeMs: parseAlertAgeMs(),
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
      alert_sent: result.alertSent,
      ses_failed: result.sesFailed,
    };

    if (result.incident.activeSignals.length > 0 || result.sesFailed) {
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
