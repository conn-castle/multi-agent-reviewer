"use client";

import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type FormEvent,
} from "react";
import type { GitHubAccount } from "../lib/account";
import { readJSONResponse } from "../lib/client-response";
import type { AccountTrial } from "../lib/licensing";
import type {
  BillingSummary,
  ProrationQuote,
  QuoteResult,
  SeatAddResult,
} from "../lib/stripe-types";

export type BillingSectionProps = {
  accountId: string;
  accountRevision: number;
  selectedAccounts: GitHubAccount[];
  trial: AccountTrial | null;
  initialBilling?: BillingSummary | null;
  onWorkspaceChanged?: () => Promise<void> | void;
  onBillingChanged?: (summary: BillingSummary) => void;
};

type BillingDialog =
  | { kind: "add_seat" }
  | { kind: "remove_seat"; profile: GitHubAccount }
  | { kind: "cancel_renewal" }
  | { kind: "restore_renewal" };

function formatCurrency(cents: number, currency = "usd"): string {
  try {
    return new Intl.NumberFormat("en-US", {
      style: "currency",
      currency: currency.toUpperCase(),
    }).format(cents / 100);
  } catch {
    return `$${(cents / 100).toFixed(2)}`;
  }
}

function formatDate(iso: string | null | undefined): string {
  if (!iso) return "—";
  const parsed = Date.parse(iso);
  if (!Number.isFinite(parsed)) return "—";
  return new Date(parsed).toLocaleDateString("en-US", {
    year: "numeric",
    month: "short",
    day: "numeric",
  });
}

export function statusBadge(
  status: BillingSummary["licenseStatus"],
  cancelAtPeriodEnd: boolean,
): { label: string; tone: string } {
  switch (status) {
    case "paid":
      return cancelAtPeriodEnd
        ? { label: "Canceling at period end", tone: "pill warning" }
        : { label: "Active", tone: "pill" };
    case "payment_recovery":
      return { label: "Payment recovery", tone: "pill warning" };
    case "payment_paused":
      return { label: "Paused", tone: "pill danger" };
    case "subscription_expired":
      return { label: "Subscription expired", tone: "pill danger" };
    case "trial_active":
      return { label: "Trial active", tone: "pill neutral" };
    case "trial_expired":
      return { label: "Trial expired", tone: "pill danger" };
    default:
      return { label: "Trial not started", tone: "pill neutral" };
  }
}

function errorMessage(error: unknown): string {
  return error instanceof Error && error.name !== "TimeoutError"
    ? error.message
    : "Billing status could not be confirmed. Refresh and try again.";
}

async function fetchBillingJSON<T>(
  path: string,
  body?: Record<string, unknown>,
  valid: (value: Record<string, unknown>) => boolean = () => true,
): Promise<T> {
  const response = await fetch(`/api/account/billing${path}`, {
    ...(body === undefined
      ? { method: "GET" }
      : {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        }),
    cache: "no-store",
    signal: AbortSignal.timeout(30_000),
  });
  return (await readJSONResponse(
    response,
    "The billing request could not be confirmed. Refresh your billing status before retrying.",
    valid,
  )) as T;
}

const isSummary = (value: Record<string, unknown>) =>
  typeof value.accountId === "string" &&
  Number.isSafeInteger(value.accountRevision) &&
  typeof value.licenseStatus === "string";

export const readBillingSummary = () =>
  fetchBillingJSON<BillingSummary>("", undefined, isSummary);

export function reconcilePendingActionUrl(
  currentUrl: string | null,
  next: BillingSummary,
): string | null {
  const hasPending = next.pendingSeats.some(
    (item) => item.status === "requires_action" || item.status === "pending",
  );
  return hasPending ? currentUrl : null;
}

export default function BillingSection({
  accountId,
  accountRevision,
  selectedAccounts,
  trial,
  initialBilling = null,
  onWorkspaceChanged,
  onBillingChanged,
}: BillingSectionProps) {
  const [summary, setSummary] = useState<BillingSummary | null>(initialBilling);
  const [loading, setLoading] = useState(initialBilling === null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [pendingActionUrl, setPendingActionUrl] = useState<string | null>(null);
  const [dialog, setDialog] = useState<BillingDialog | null>(null);
  const [dialogError, setDialogError] = useState("");
  const [lookupLogin, setLookupLogin] = useState("");
  const [quoteResult, setQuoteResult] = useState<QuoteResult | null>(null);
  const [clientNowMs, setClientNowMs] = useState<number | null>(null);
  const dialogRef = useRef<HTMLDialogElement>(null);

  const applySummary = useCallback(
    (next: BillingSummary) => {
      setSummary(next);
      setPendingActionUrl((current) =>
        reconcilePendingActionUrl(current, next),
      );
      onBillingChanged?.(next);
    },
    [onBillingChanged],
  );

  const loadSummary = useCallback(
    async (syncFirst = false) => {
      setLoading(true);
      setError("");
      try {
        const next = syncFirst
          ? await fetchBillingJSON<BillingSummary>("/sync", {}, isSummary)
          : await readBillingSummary();
        applySummary(next);
      } catch (failure) {
        setError(errorMessage(failure));
      } finally {
        setLoading(false);
      }
    },
    [applySummary],
  );

  useEffect(() => {
    const hasCheckoutReturn =
      typeof window !== "undefined" &&
      new URLSearchParams(window.location.search).get("billing") ===
        "checkout_success";
    void loadSummary(hasCheckoutReturn);
  }, [loadSummary]);

  useEffect(() => {
    if (dialog && !dialogRef.current?.open) dialogRef.current?.showModal();
    else if (!dialog && dialogRef.current?.open) dialogRef.current?.close();
  }, [dialog]);

  const effectiveRevision = summary?.accountRevision ?? accountRevision;
  const effectiveAccounts = summary?.selectedAccounts ?? selectedAccounts;
  const effectiveTrial = summary?.trial ??
    trial ?? { status: "trial_not_started" };
  const effectiveStatus = summary?.licenseStatus ?? effectiveTrial.status;
  const trialEndMs =
    effectiveStatus === "trial_active" && effectiveTrial.trial_ends_at
      ? Date.parse(effectiveTrial.trial_ends_at)
      : Number.NaN;
  const hasValidTrialEnd = Number.isFinite(trialEndMs);

  useEffect(() => {
    if (!hasValidTrialEnd) {
      setClientNowMs(null);
      return;
    }
    let timer: ReturnType<typeof setTimeout> | undefined;
    const scheduleNext = () => {
      clearTimeout(timer);
      const now = Date.now();
      setClientNowMs(now);
      const nextMidnight = new Date(now);
      nextMidnight.setHours(24, 0, 0, 0);
      let nextTick = nextMidnight.getTime();
      if (trialEndMs > now && trialEndMs < nextTick) {
        nextTick = trialEndMs;
      }
      const delay = Math.min(
        Math.max(nextTick - now + 50, 1_000),
        24 * 60 * 60 * 1000,
      );
      timer = setTimeout(scheduleNext, delay);
    };
    scheduleNext();
    const onVisibility = () => {
      if (document.visibilityState === "visible") scheduleNext();
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [hasValidTrialEnd, trialEndMs]);
  const unitCents = summary?.unitAmountCents ?? 500;
  const currency = summary?.currency ?? "usd";
  const badge = statusBadge(
    effectiveStatus,
    summary?.cancelAtPeriodEnd ?? false,
  );
  const hasSubscription =
    effectiveStatus === "paid" ||
    effectiveStatus === "payment_recovery" ||
    effectiveStatus === "payment_paused" ||
    effectiveStatus === "subscription_expired";

  async function startCheckout() {
    if (busy || effectiveAccounts.length === 0) return;
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const result = await fetchBillingJSON<{ url: string }>(
        "/checkout",
        { revision: effectiveRevision },
        (value) => typeof value.url === "string",
      );
      window.location.assign(result.url);
    } catch (failure) {
      setError(errorMessage(failure));
      setBusy(false);
    }
  }

  async function openPortal() {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      const result = await fetchBillingJSON<{ url: string }>(
        "/portal",
        {},
        (value) => typeof value.url === "string",
      );
      window.location.assign(result.url);
    } catch (failure) {
      setError(errorMessage(failure));
      setBusy(false);
    }
  }

  async function requestQuote(event: FormEvent) {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    setDialogError("");
    setQuoteResult(null);
    try {
      const result = await fetchBillingJSON<QuoteResult>(
        "/quote",
        { revision: effectiveRevision, login: lookupLogin },
        (value) =>
          value.mode === "reuse_capacity" || value.mode === "proration_quote",
      );
      setQuoteResult(result);
    } catch (failure) {
      setDialogError(errorMessage(failure));
    } finally {
      setBusy(false);
    }
  }

  async function confirmSeatAdd() {
    if (busy || !quoteResult) return;
    setBusy(true);
    setDialogError("");
    setNotice("");
    setPendingActionUrl(null);
    try {
      const payload =
        quoteResult.mode === "reuse_capacity"
          ? {
              revision: quoteResult.revision,
              login: quoteResult.profile.login,
              id: quoteResult.profile.id,
              confirmed: true,
            }
          : {
              revision: quoteResult.quote.accountRevision,
              login: quoteResult.quote.githubLogin,
              id: quoteResult.quote.githubId,
              quote_id: quoteResult.quote.quoteId,
              confirmed: true,
            };
      const result = await fetchBillingJSON<SeatAddResult>(
        "/seats/add",
        payload,
        (value) =>
          (value.status === "succeeded" ||
            value.status === "requires_action") &&
          typeof value.summary === "object",
      );
      applySummary(result.summary);
      await onWorkspaceChanged?.();
      setDialog(null);
      setQuoteResult(null);
      setLookupLogin("");
      if (result.status === "requires_action") {
        setPendingActionUrl(result.hosted_invoice_url);
        setNotice(
          "Payment authentication is required before this GitHub seat becomes active.",
        );
      } else {
        setNotice(
          quoteResult.mode === "reuse_capacity"
            ? `@${quoteResult.profile.login} assigned using existing paid capacity ($0).`
            : `@${quoteResult.quote.githubLogin} added and paid.`,
        );
      }
    } catch (failure) {
      setDialogError(errorMessage(failure));
    } finally {
      setBusy(false);
    }
  }

  async function confirmSeatRemove(profile: GitHubAccount) {
    if (busy) return;
    setBusy(true);
    setDialogError("");
    setNotice("");
    try {
      const next = await fetchBillingJSON<BillingSummary>(
        "/seats/remove",
        { revision: effectiveRevision, id: profile.id, confirmed: true },
        isSummary,
      );
      applySummary(next);
      await onWorkspaceChanged?.();
      setDialog(null);
      setNotice(
        `@${profile.login} removed. Existing paid capacity remains reusable until renewal.`,
      );
    } catch (failure) {
      setDialogError(errorMessage(failure));
    } finally {
      setBusy(false);
    }
  }

  async function confirmRenewalToggle(cancel: boolean) {
    if (busy) return;
    setBusy(true);
    setDialogError("");
    setNotice("");
    try {
      const next = await fetchBillingJSON<BillingSummary>(
        cancel ? "/cancel" : "/restore",
        { revision: effectiveRevision, confirmed: true },
        isSummary,
      );
      applySummary(next);
      setDialog(null);
      setNotice(
        cancel
          ? "Renewal canceled. Paid seats remain active through the current period."
          : "Subscription renewal restored.",
      );
    } catch (failure) {
      setDialogError(errorMessage(failure));
    } finally {
      setBusy(false);
    }
  }

  const pendingInvoiceSeat = summary?.pendingSeats.find(
    (item) => item.status === "requires_action" || item.status === "pending",
  );
  const actionInvoiceUrl =
    pendingActionUrl ?? pendingInvoiceSeat?.hostedInvoiceUrl ?? null;

  const monthlyCost = formatCurrency(
    effectiveAccounts.length * unitCents,
    currency,
  );
  const activePaidCost = formatCurrency(
    (summary?.paidCapacity ?? 0) * unitCents,
    currency,
  );
  const trialCountdown = (() => {
    if (!hasValidTrialEnd || clientNowMs === null) return null;
    const formatted = formatDate(effectiveTrial.trial_ends_at);
    if (trialEndMs <= clientNowMs) return `Trial ended (${formatted})`;
    const now = new Date(clientNowMs);
    const endDate = new Date(trialEndMs);
    const todayStart = new Date(
      now.getFullYear(),
      now.getMonth(),
      now.getDate(),
    );
    const endStart = new Date(
      endDate.getFullYear(),
      endDate.getMonth(),
      endDate.getDate(),
    );
    const days = Math.round(
      (endStart.getTime() - todayStart.getTime()) / (24 * 60 * 60 * 1000),
    );
    if (days <= 0) return `Ends today (${formatted})`;
    if (days === 1) return `1 day left in trial · ends ${formatted}`;
    return `${days} days left in trial · ends ${formatted}`;
  })();

  const feedback = (
    <>
      {loading && <p role="status">Loading billing status…</p>}
      {error && (
        <div className="notice danger" role="alert">
          <div>
            <strong>Billing request could not be completed</strong>
            {error}
          </div>
          <button onClick={() => void loadSummary(true)} disabled={busy}>
            Refresh billing
          </button>
        </div>
      )}
      {notice && (
        <div className="toast" role="status">
          {notice}
        </div>
      )}
      {summary?.staleReason && (
        <div className="notice warning" role="alert">
          <div>
            <strong>Billing synchronization needs attention</strong>
            Stripe state could not be confirmed recently. Existing customer
            outage grace is preserved while reconciliation retries.
          </div>
          <button onClick={() => void loadSummary(true)} disabled={busy}>
            Sync now
          </button>
        </div>
      )}
    </>
  );
  // A stale projection can fall back to trial history even for a paying customer.
  if (summary?.staleReason && !summary.billingLicense) return feedback;

  return (
    <div data-account-id={accountId}>
      {feedback}
      {effectiveStatus === "payment_recovery" && (
        <div className="notice warning" role="alert">
          <div>
            <strong>Payment recovery active</strong>
            Your renewal payment failed. Covered GitHub accounts keep access
            until {formatDate(summary?.recoveryEndsAt)}. Adding new paid seats
            is blocked until the overdue invoice is paid.
          </div>
          <button
            className="primary"
            onClick={() => void openPortal()}
            disabled={busy}
          >
            Update payment method
          </button>
        </div>
      )}

      {effectiveStatus === "payment_paused" && (
        <div className="notice danger" role="alert">
          <div>
            <strong>
              Commercial reviews paused after 14-day recovery window
            </strong>
            The recovery deadline ({formatDate(summary?.recoveryEndsAt)})
            passed. Running reviews, history, dashboards, and your selected
            GitHub accounts are retained. Update your payment method, then
            choose <strong>Resume</strong> on any blocked GitHub Check.
          </div>
          <button
            className="primary"
            onClick={() => void openPortal()}
            disabled={busy}
          >
            Update payment method
          </button>
        </div>
      )}

      {effectiveStatus === "trial_expired" && (
        <div className="notice danger" role="alert">
          <div>
            <strong>Your 14-day commercial trial has ended</strong>
            {summary
              ? "New commercial reviews are paused until you subscribe. Your selected GitHub accounts, dashboards, and review history are retained."
              : "Subscription status is unconfirmed. If you already subscribe, you don’t need to subscribe again."}
          </div>
          {effectiveAccounts.length ? (
            <button
              className="primary"
              onClick={() => void startCheckout()}
              disabled={busy}
            >
              {`Subscribe · ${monthlyCost} / month`}
            </button>
          ) : (
            <a className="button primary" href="#accounts">
              Select accounts to subscribe
            </a>
          )}
        </div>
      )}

      {effectiveStatus === "subscription_expired" && (
        <div className="notice danger" role="alert">
          <div>
            <strong>Subscription expired</strong>
            Your subscription ended on {formatDate(summary?.currentPeriodEnd)}.
            Your selected GitHub accounts and history are retained. Resubscribe
            below, then choose <strong>Resume</strong> on any blocked GitHub
            Check.
          </div>
          <button
            className="primary"
            onClick={() => void startCheckout()}
            disabled={busy || effectiveAccounts.length === 0}
          >
            Resubscribe · {monthlyCost} / month
          </button>
        </div>
      )}

      {actionInvoiceUrl && (
        <div className="notice warning" role="alert">
          <div>
            <strong>Additional payment authentication required</strong>
            {pendingInvoiceSeat
              ? `@${pendingInvoiceSeat.githubAccount.login} stays pending until its prorated invoice is paid.`
              : "Complete invoice confirmation before the seat becomes active."}
          </div>
          <div className="actions">
            <a
              className="button primary"
              href={actionInvoiceUrl}
              target="_blank"
              rel="noreferrer"
            >
              Complete payment authentication
            </a>
            <button onClick={() => void loadSummary(true)} disabled={busy}>
              Refresh billing status
            </button>
          </div>
        </div>
      )}

      <div className="billing-layout">
        <section className="billing-plan">
          <div className="section-header">
            <h2>Commercial subscription</h2>
            <span className={badge.tone}>{badge.label}</span>
          </div>
          <div className="section-body">
            <p className="billing-amount">
              {hasSubscription && effectiveStatus !== "subscription_expired"
                ? activePaidCost
                : monthlyCost}{" "}
              <small>/ month</small>
            </p>
            <p className="plan-description">
              {hasSubscription && effectiveStatus !== "subscription_expired"
                ? `${summary?.paidCapacity ?? 0} paid seats × ${formatCurrency(unitCents, currency)}.`
                : `${effectiveAccounts.length} selected GitHub accounts × ${formatCurrency(unitCents, currency)}. Non-commercial installations are free.`}
            </p>

            {effectiveStatus === "trial_active" && (
              <p className="trial-countdown">
                {trialCountdown ? (
                  <>
                    <strong>{trialCountdown}</strong>. Trials never charge
                    automatically.
                  </>
                ) : (
                  "Trials never charge automatically."
                )}
              </p>
            )}

            {summary?.scheduledQuantity !== null &&
              summary?.scheduledQuantity !== undefined &&
              effectiveStatus === "paid" && (
                <div className="notice">
                  <div>
                    <strong>
                      Next renewal reduced to {summary.scheduledQuantity} seats
                    </strong>
                    {summary.reusableSeats > 0
                      ? `You can reassign ${summary.reusableSeats} freed paid seat(s) at $0 through ${formatDate(summary.currentPeriodEnd)}.`
                      : `Takes effect on ${formatDate(summary.currentPeriodEnd)} with no partial-period credit.`}
                  </div>
                </div>
              )}

            <div className="actions">
              {!hasSubscription && effectiveStatus !== "trial_expired" && (
                <button
                  className="primary"
                  onClick={() => void startCheckout()}
                  disabled={busy || effectiveAccounts.length === 0}
                >
                  {`Subscribe · ${monthlyCost} / month`}
                </button>
              )}

              {effectiveStatus === "paid" && (
                <>
                  {!summary?.cancelAtPeriodEnd && (
                    <button
                      className="primary"
                      onClick={() => {
                        setDialogError("");
                        setQuoteResult(null);
                        setLookupLogin("");
                        setDialog({ kind: "add_seat" });
                      }}
                      disabled={busy}
                    >
                      + Add licensed seat
                    </button>
                  )}
                  <button onClick={() => void openPortal()} disabled={busy}>
                    Manage payment &amp; invoices
                  </button>
                  {summary?.cancelAtPeriodEnd ? (
                    <button
                      className="primary"
                      onClick={() => {
                        setDialogError("");
                        setDialog({ kind: "restore_renewal" });
                      }}
                      disabled={busy}
                    >
                      Restore renewal
                    </button>
                  ) : (
                    <button
                      onClick={() => {
                        setDialogError("");
                        setDialog({ kind: "cancel_renewal" });
                      }}
                      disabled={busy}
                    >
                      Cancel renewal
                    </button>
                  )}
                </>
              )}

              {(effectiveStatus === "payment_recovery" ||
                effectiveStatus === "payment_paused") && (
                <button
                  className="primary"
                  onClick={() => void openPortal()}
                  disabled={busy}
                >
                  Manage payment &amp; invoices
                </button>
              )}

              <a className="button" href="#accounts">
                Manage selected accounts
              </a>
            </div>

            {(!hasSubscription || effectiveStatus === "subscription_expired") &&
              effectiveAccounts.length === 0 && (
                <p className="footnote">
                  Select at least one GitHub account before starting a
                  subscription.
                </p>
              )}
          </div>
        </section>

        <section className="billing-details">
          <h2>Subscription details</h2>
          <div className="bill-line">
            <span>Selected accounts</span>
            <strong>{effectiveAccounts.length}</strong>
          </div>
          <div className="bill-line">
            <span>Paid capacity</span>
            <strong>
              {hasSubscription && effectiveStatus !== "subscription_expired"
                ? (summary?.paidCapacity ?? 0)
                : 0}
            </strong>
          </div>
          {summary && summary.reusableSeats > 0 && (
            <div className="bill-line">
              <span>Reusable paid seats ($0)</span>
              <strong>{summary.reusableSeats}</strong>
            </div>
          )}
          {summary?.scheduledQuantity !== null &&
            summary?.scheduledQuantity !== undefined && (
              <div className="bill-line">
                <span>Next renewal quantity</span>
                <strong>{summary.scheduledQuantity}</strong>
              </div>
            )}
          {summary?.currentPeriodEnd && (
            <div className="bill-line">
              <span>
                {summary.cancelAtPeriodEnd ? "Paid through" : "Next renewal"}
              </span>
              <strong>{formatDate(summary.currentPeriodEnd)}</strong>
            </div>
          )}
          <p className="footnote">
            New paid seats beyond paid capacity show an exact prorated quote
            before charging. Reductions apply at renewal without partial-period
            credits.
          </p>
        </section>
      </div>

      {hasSubscription && effectiveAccounts.length > 0 && (
        <div className="table-frame" style={{ marginTop: "1rem" }}>
          <div className="table-toolbar">
            <div className="table-title">
              Licensed GitHub seats{" "}
              <span className="count-label">{effectiveAccounts.length}</span>
            </div>
          </div>
          <table className="account-table" aria-label="Licensed GitHub seats">
            <thead>
              <tr>
                <th>Name</th>
                <th>GitHub account</th>
                <th>Status</th>
                <th>
                  <span className="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {effectiveAccounts.map((item) => (
                <tr key={item.id}>
                  <td>{item.name ?? item.login}</td>
                  <td>
                    <strong>@{item.login}</strong>
                  </td>
                  <td>
                    <span className="row-status selected">
                      {effectiveStatus === "paid" ||
                      effectiveStatus === "payment_recovery"
                        ? "Covered"
                        : "Retained"}
                    </span>
                  </td>
                  <td className="row-action">
                    {effectiveStatus !== "subscription_expired" && (
                      <button
                        aria-label={`Remove seat ${item.login}`}
                        disabled={busy}
                        onClick={() => {
                          setDialogError("");
                          setDialog({ kind: "remove_seat", profile: item });
                        }}
                      >
                        Remove seat
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <dialog
        ref={dialogRef}
        aria-labelledby="billing-dialog-title"
        onCancel={(event) => {
          if (busy) event.preventDefault();
          else setDialog(null);
        }}
      >
        {dialog && (
          <>
            <div className="dialog-header">
              <h2 id="billing-dialog-title">
                {dialog.kind === "add_seat"
                  ? "Add licensed GitHub seat"
                  : dialog.kind === "remove_seat"
                    ? `Remove @${dialog.profile.login}?`
                    : dialog.kind === "cancel_renewal"
                      ? "Cancel subscription renewal?"
                      : "Restore subscription renewal?"}
              </h2>
              <button
                className="close"
                aria-label="Close dialog"
                disabled={busy}
                onClick={() => setDialog(null)}
              >
                ×
              </button>
            </div>

            {dialog.kind === "add_seat" && (
              <>
                <p className="muted">
                  Look up the GitHub user or bot account to preview the exact
                  cost before adding.
                </p>
                <form className="lookup-form" onSubmit={requestQuote}>
                  <label htmlFor="billing-github-login">GitHub username</label>
                  <input
                    id="billing-github-login"
                    type="text"
                    maxLength={40}
                    value={lookupLogin}
                    required
                    autoComplete="off"
                    disabled={busy}
                    onChange={(event) => {
                      setLookupLogin(event.target.value);
                      setQuoteResult(null);
                    }}
                  />
                  <button disabled={busy}>
                    {busy ? "Checking…" : "Preview seat"}
                  </button>
                </form>

                {quoteResult?.mode === "reuse_capacity" && (
                  <div className="profile">
                    <span className="avatar" aria-hidden="true">
                      {quoteResult.profile.login[0].toUpperCase()}
                    </span>
                    <div>
                      <strong>
                        {quoteResult.profile.name ?? quoteResult.profile.login}
                      </strong>
                      <p>
                        @{quoteResult.profile.login} ·{" "}
                        <strong>$0.00 due</strong> (reuses paid capacity through{" "}
                        {formatDate(summary?.currentPeriodEnd)})
                      </p>
                    </div>
                  </div>
                )}

                {quoteResult?.mode === "proration_quote" && (
                  <QuoteSummaryCard quote={quoteResult.quote} />
                )}
              </>
            )}

            {dialog.kind === "remove_seat" && (
              <p className="muted">
                Removing @{dialog.profile.login} unassigns this seat
                immediately. Your paid capacity stays reusable at $0 until{" "}
                {formatDate(summary?.currentPeriodEnd)}, and your next renewal
                reduces to {Math.max(0, effectiveAccounts.length - 1)} seats
                with no partial-period credit.
              </p>
            )}

            {dialog.kind === "cancel_renewal" && (
              <p className="muted">
                Your paid seats remain active through{" "}
                {formatDate(summary?.currentPeriodEnd)}. No further renewal
                invoices will be charged unless you restore renewal.
              </p>
            )}

            {dialog.kind === "restore_renewal" && (
              <p className="muted">
                Your subscription will renew on{" "}
                {formatDate(summary?.currentPeriodEnd)} for your{" "}
                {effectiveAccounts.length} currently selected seats.
              </p>
            )}

            {dialogError && (
              <div className="field-error" role="alert">
                {dialogError}
              </div>
            )}

            <div className="dialog-actions">
              <button disabled={busy} onClick={() => setDialog(null)}>
                Cancel
              </button>

              {dialog.kind === "add_seat" && (
                <button
                  className="primary"
                  disabled={busy || !quoteResult}
                  onClick={() => void confirmSeatAdd()}
                >
                  {quoteResult?.mode === "proration_quote"
                    ? `Confirm & pay ${formatCurrency(
                        quoteResult.quote.amountDueCents,
                        quoteResult.quote.currency,
                      )}`
                    : "Assign seat ($0)"}
                </button>
              )}

              {dialog.kind === "remove_seat" && (
                <button
                  className="danger-button"
                  disabled={busy}
                  onClick={() => void confirmSeatRemove(dialog.profile)}
                >
                  Remove seat
                </button>
              )}

              {dialog.kind === "cancel_renewal" && (
                <button
                  className="danger-button"
                  disabled={busy}
                  onClick={() => void confirmRenewalToggle(true)}
                >
                  Cancel renewal
                </button>
              )}

              {dialog.kind === "restore_renewal" && (
                <button
                  className="primary"
                  disabled={busy}
                  onClick={() => void confirmRenewalToggle(false)}
                >
                  Restore renewal
                </button>
              )}
            </div>
          </>
        )}
      </dialog>
    </div>
  );
}

function QuoteSummaryCard({ quote }: { quote: ProrationQuote }) {
  return (
    <div className="profile">
      <span className="avatar" aria-hidden="true">
        {quote.githubLogin[0].toUpperCase()}
      </span>
      <div>
        <strong>{quote.githubName ?? quote.githubLogin}</strong>
        <p>
          @{quote.githubLogin} · New total: {quote.quantity} seats
          <br />
          Prorated charge today:{" "}
          <strong>
            {formatCurrency(quote.amountDueCents, quote.currency)}
          </strong>{" "}
          (through {formatDate(new Date(quote.periodEnd * 1000).toISOString())})
        </p>
      </div>
    </div>
  );
}
