import type { AccountStore } from "./account.ts";
import { parseAcquisitionCookie, posthogToken } from "./marketing-analytics.ts";

export type FirstPaymentProperties = {
  amount_minor: number;
  currency: string;
  seat_count: number;
};

export const serverAnalyticsEnabled = () =>
  process.env.MAR_ANALYTICS_ENABLED === "true";

export const logAnalyticsError = (event: string, error: unknown) =>
  console.error(
    JSON.stringify({
      level: "error",
      event,
      error_name: error instanceof Error ? error.name : "UnknownError",
    }),
  );

export async function recordAccountAcquisition(
  store: AccountStore,
  accountId: string,
  cookieHeader: string | null,
) {
  if (!serverAnalyticsEnabled() || !store.saveAcquisition) return;
  try {
    const attribution = parseAcquisitionCookie(cookieHeader);
    if (attribution) await store.saveAcquisition(accountId, attribution);
  } catch (error) {
    logAnalyticsError("acquisition_save_failed", error);
  }
}

export async function readAcquisition(
  accountId: string,
  get: AccountStore["getAcquisition"],
) {
  try {
    return (await get?.(accountId)) ?? null;
  } catch (error) {
    logAnalyticsError("acquisition_read_failed", error);
    return null;
  }
}

export async function captureServerConversion(
  event: "commercial_trial_started" | "first_payment_received",
  accountId: string,
  getAcquisition?: AccountStore["getAcquisition"],
  properties?: FirstPaymentProperties,
) {
  if (!serverAnalyticsEnabled()) return;
  try {
    const attribution = await readAcquisition(accountId, getAcquisition);
    const res = await fetch("https://us.i.posthog.com/i/v0/e/", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        api_key: posthogToken,
        event,
        distinct_id: accountId,
        properties: {
          ...attribution,
          ...properties,
          product: "mar",
          $process_person_profile: false,
        },
      }),
      cache: "no-store",
      redirect: "error",
      signal: AbortSignal.timeout(2_500),
    });
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
  } catch (error) {
    logAnalyticsError("conversion_analytics_failed", error);
  }
}
