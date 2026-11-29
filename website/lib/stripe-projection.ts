import type { AccountTrial, BillingLicense } from "./licensing.ts";
import type { AccountBillingRecord } from "./stripe-types.ts";

const MAX_RFC3339_EPOCH_SECONDS = 253_402_300_799; // 9999-12-31T23:59:59Z

function toRfc3339FromEpochSeconds(seconds: number | null): string {
  if (
    seconds === null ||
    !Number.isSafeInteger(seconds) ||
    seconds <= 0 ||
    seconds > MAX_RFC3339_EPOCH_SECONDS
  ) {
    throw new Error("Invalid billing period timestamp.");
  }
  return new Date(seconds * 1000).toISOString();
}

function normalizeGitHubIds(ids: number[]): number[] {
  const seen = new Set<number>();
  for (const id of ids) {
    if (!Number.isSafeInteger(id) || id <= 0) {
      throw new Error("Invalid GitHub account assignment ID.");
    }
    seen.add(id);
  }
  return [...seen].sort((a, b) => a - b);
}

/**
 * Projects stored billing state and assigned GitHub account IDs into the
 * exact `BillingLicense` contract consumed by `GET /api/license` and Go's
 * `internal/licensing.License` (`DisallowUnknownFields()` + `Valid()`).
 *
 * Returns `null` when no subscription has ever been paid/active so
 * `Licensing.license()` falls through to the account's no-card trial.
 * Throws on stale/corrupt/unconfirmed billing state so the caller fails
 * closed with HTTP `503 licensing_unavailable` (preserving outage grace).
 */
export function projectBillingLicense(
  billing: AccountBillingRecord | null,
  assignedGitHubIds: number[],
  nowMs: number,
): BillingLicense | null {
  if (!billing) return null;

  if (billing.staleReason) {
    throw new Error(`Billing projection is stale: ${billing.staleReason}`);
  }

  if (
    !billing.stripeSubscriptionId ||
    ((billing.subscriptionStatus === "none" ||
      billing.subscriptionStatus === "incomplete" ||
      billing.subscriptionStatus === "incomplete_expired") &&
      !billing.hasEverPaid)
  ) {
    return null;
  }

  if (!Number.isSafeInteger(billing.paidCapacity) || billing.paidCapacity < 0) {
    throw new Error("Invalid paid seat capacity on billing record.");
  }

  const normalizedIds = normalizeGitHubIds(assignedGitHubIds);
  const coveredIds = normalizedIds.slice(0, billing.paidCapacity);

  switch (billing.subscriptionStatus) {
    case "active":
    case "trialing": {
      const paidThrough = toRfc3339FromEpochSeconds(billing.currentPeriodEnd);
      const periodEndMs = billing.currentPeriodEnd! * 1000;
      if (billing.cancelAtPeriodEnd && nowMs >= periodEndMs) {
        return {
          status: "subscription_expired",
          paid_through: paidThrough,
        };
      }
      return {
        status: "paid",
        paid_through: paidThrough,
        licensed_github_ids: coveredIds,
      };
    }

    case "past_due":
    case "unpaid": {
      const recoveryEndsAt = toRfc3339FromEpochSeconds(billing.recoveryEndsAt);
      const recoveryEndsAtMs = billing.recoveryEndsAt! * 1000;
      if (nowMs < recoveryEndsAtMs) {
        return {
          status: "payment_recovery",
          recovery_ends_at: recoveryEndsAt,
          licensed_github_ids: coveredIds,
        };
      }
      return {
        status: "payment_paused",
        recovery_ends_at: recoveryEndsAt,
      };
    }

    case "paused": {
      const deadline = billing.recoveryEndsAt ?? billing.currentPeriodEnd;
      return {
        status: "payment_paused",
        recovery_ends_at: toRfc3339FromEpochSeconds(deadline),
      };
    }

    case "canceled": {
      if (!billing.hasEverPaid) return null;
      const effectivePaidThroughSec =
        billing.endedAt !== null &&
        billing.currentPeriodEnd !== null &&
        billing.endedAt < billing.currentPeriodEnd
          ? billing.endedAt
          : (billing.currentPeriodEnd ?? billing.endedAt);
      const paidThrough = toRfc3339FromEpochSeconds(effectivePaidThroughSec);
      const paidThroughMs = effectivePaidThroughSec! * 1000;
      if (nowMs < paidThroughMs && billing.endedAt === null) {
        return {
          status: "paid",
          paid_through: paidThrough,
          licensed_github_ids: coveredIds,
        };
      }
      return {
        status: "subscription_expired",
        paid_through: paidThrough,
      };
    }

    default:
      throw new Error(
        `Unsupported subscription status: ${String(billing.subscriptionStatus)}`,
      );
  }
}

export function effectiveSummaryStatus(
  billingLicense: BillingLicense | null,
  trial: AccountTrial,
): BillingLicense["status"] | AccountTrial["status"] {
  return billingLicense ? billingLicense.status : trial.status;
}
