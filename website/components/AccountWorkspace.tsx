"use client";

import AccountFrame, { NavIcon, views, type View } from "./AccountFrame";
import Installations, {
  validInstallations,
  type Installation,
} from "./Installations";
import AccountHome from "./AccountHome";
import BillingSection, {
  readBillingSummary,
  statusBadge,
  type BillingSectionProps,
} from "./BillingSection";
import type { AccountTrial } from "../lib/licensing";
import type { BillingSummary } from "../lib/stripe-types";
import { readJSONResponse } from "../lib/client-response";
import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type FormEvent,
} from "react";
import type {
  AccountWorkspace as Workspace,
  GitHubAccount,
} from "../lib/account";

type DialogState =
  | { kind: "add" }
  | { kind: "remove"; profile: GitHubAccount }
  | { kind: "delete_account" };
export type InitialAccountState =
  | { workspace: Workspace; trial: AccountTrial; installations: Installation[] }
  | { error: string };
async function request(path = "", value?: unknown) {
  const response = await fetch(`/api/account${path}`, {
    ...(value === undefined
      ? {}
      : {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(value),
        }),
    cache: "no-store",
    signal: AbortSignal.timeout(30_000),
  });
  return readJSONResponse(
    response,
    "The account request could not be confirmed. Refresh the saved account before trying again.",
    (value) =>
      path === "/license"
        ? typeof value.trial?.status === "string"
        : path === "/installations"
          ? validInstallations(value)
          : path === "/github/lookup"
            ? Number.isSafeInteger(value.profile?.id) &&
              typeof value.profile?.login === "string"
            : path === "/delete"
              ? value.deleted === true
              : typeof value.account?.id === "string" &&
                Number.isSafeInteger(value.account?.revision) &&
                Array.isArray(value.github),
  );
}
function message(error: unknown) {
  return error instanceof Error && error.name !== "TimeoutError"
    ? error.message
    : "We couldn't confirm the change. Refresh the saved account before retrying.";
}
function renderBillingContent(props: BillingSectionProps) {
  return <BillingSection {...props} />;
}
export default function AccountWorkspace({
  name,
  email,
  initial,
}: {
  name: string;
  email: string | null;
  initial?: InitialAccountState;
}) {
  const [workspace, setWorkspace] = useState<Workspace | null>(
    initial && "workspace" in initial ? initial.workspace : null,
  );
  const [trial, setTrial] = useState<AccountTrial | null>(
    initial && "trial" in initial ? initial.trial : null,
  );
  const [installations, setInstallations] = useState<Installation[]>(
    initial && "installations" in initial ? initial.installations : [],
  );
  const [savedBilling, setBillingSummary] = useState<BillingSummary | null>(
    null,
  );
  const [billingError, setBillingError] = useState("");
  const [view, setView] = useState<View>("home");
  const [error, setError] = useState(
    initial && "error" in initial ? initial.error : "",
  );
  const [notice, setNotice] = useState("");
  const [loading, setLoading] = useState(!initial);
  const [busy, setBusy] = useState(false);
  const [filter, setFilter] = useState("");
  const [dialog, setDialog] = useState<DialogState | null>(null);
  const [dialogError, setDialogError] = useState("");
  const [login, setLogin] = useState("");
  const [profile, setProfile] = useState<GitHubAccount | null>(null);
  const [deleteConfirmed, setDeleteConfirmed] = useState(false);
  const dialogRef = useRef<HTMLDialogElement>(null);
  const mainRef = useRef<HTMLElement>(null);
  const refresh = useCallback(
    async ({ silent = false }: { silent?: boolean } = {}) => {
      if (!silent) {
        setLoading(true);
        setError("");
        setBillingSummary(null);
      }
      try {
        const [saved, licensing, linked] = await Promise.all([
          request(),
          request("/license"),
          request("/installations"),
        ]);
        setWorkspace(saved);
        setTrial(licensing.trial);
        setInstallations(linked.installations);
        if (silent) setError("");
      } catch (failure) {
        if (!silent) {
          setError(message(failure));
          setTrial(null);
        }
      } finally {
        if (!silent) setLoading(false);
      }
    },
    [],
  );
  useEffect(() => {
    if (!initial) void refresh();
  }, [refresh, initial]);
  useEffect(() => {
    const navigate = () => {
      const hash = window.location.hash.slice(1);
      setView(Object.hasOwn(views, hash) ? (hash as View) : "home");
    };
    navigate();
    window.addEventListener("hashchange", navigate);
    return () => window.removeEventListener("hashchange", navigate);
  }, []);
  useEffect(() => {
    if (dialog && !dialogRef.current?.open) dialogRef.current?.showModal();
    else if (!dialog && dialogRef.current?.open) dialogRef.current?.close();
  }, [dialog]);
  function open(next: DialogState) {
    setDialogError("");
    setProfile(null);
    setLogin("");
    setDeleteConfirmed(false);
    setDialog(next);
  }
  async function deleteAccount() {
    if (!workspace || busy || !deleteConfirmed) return;
    setBusy(true);
    setDialogError("");
    setNotice("");
    try {
      await request("/delete", {
        revision: workspace.account.revision,
        confirmed: true,
      });
      try {
        const clerk = (
          window as Window & {
            Clerk?: {
              signOut?: (options?: { redirectUrl?: string }) => Promise<void>;
            };
          }
        ).Clerk;
        if (clerk?.signOut) {
          await Promise.race([
            clerk.signOut({ redirectUrl: "/" }),
            new Promise((resolve) => setTimeout(resolve, 2000)),
          ]);
        }
      } catch {
        // The Clerk user has already been deleted server-side.
      }
      window.location.assign("/");
    } catch (failure) {
      setDialogError(message(failure));
    } finally {
      setBusy(false);
    }
  }
  async function lookup(event: FormEvent) {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    setDialogError("");
    setProfile(null);
    try {
      const result = await request("/github/lookup", { login });
      if (
        workspace?.github.some((existing) => existing.id === result.profile.id)
      )
        setDialogError(
          "This account is already selected. No additional seat or charge is needed.",
        );
      else setProfile(result.profile);
    } catch (failure) {
      setDialogError(message(failure));
    } finally {
      setBusy(false);
    }
  }
  async function mutate(
    path: string,
    values: Record<string, unknown>,
    success: string,
  ) {
    if (!workspace || busy) return;
    setBusy(true);
    setDialogError("");
    setNotice("");
    try {
      setWorkspace(
        await request(path, {
          ...values,
          revision: workspace.account.revision,
        }),
      );
      setDialog(null);
      setNotice(success);
    } catch (failure) {
      setDialogError(message(failure));
    } finally {
      setBusy(false);
    }
  }
  const github = workspace?.github ?? [];
  const activeInstallations = installations.filter(
    (item) => !["disconnected", "removed"].includes(item.status),
  );
  const commercialRelevant =
    github.length > 0 ||
    (trial !== null && trial.status !== "trial_not_started") ||
    installations.some(
      (item) => item.use === "commercial" && item.status !== "unlinked",
    );
  const filtered = github.filter((item) =>
    [item.name, item.login, item.email].some((value) =>
      value?.toLowerCase().includes(filter.toLowerCase()),
    ),
  );
  const monthly = `$${github.length * 5}`;
  const currentBilling =
    savedBilling &&
    savedBilling.accountId === workspace?.account.id &&
    savedBilling.accountRevision === workspace.account.revision
      ? savedBilling
      : undefined;
  const billingSummary =
    billingError || currentBilling?.staleReason ? undefined : currentBilling;
  const commercialStatus = billingSummary?.licenseStatus;
  const subscriptionActive =
    billingSummary !== undefined &&
    (billingSummary.licenseStatus === "paid" ||
      billingSummary.licenseStatus === "payment_recovery" ||
      billingSummary.licenseStatus === "payment_paused");
  const subscriptionExpired =
    billingSummary?.licenseStatus === "subscription_expired";
  const panelBadge = billingSummary
    ? statusBadge(
        billingSummary.licenseStatus,
        billingSummary.cancelAtPeriodEnd,
      )
    : null;
  // Trial history alone cannot tell us whether a subscription supersedes it.
  const needsBilling =
    commercialRelevant &&
    (view === "accounts" ||
      view === "installations" ||
      (view === "home" &&
        installations.some(
          (item) => item.use === "commercial" && item.status === "connected",
        )));
  useEffect(() => {
    if (!needsBilling || loading || error) return;
    let current = true;
    setBillingError("");
    readBillingSummary().then(
      (summary) => {
        if (current) setBillingSummary(summary);
      },
      (failure) => {
        if (current) {
          setBillingError(message(failure));
        }
      },
    );
    return () => {
      current = false;
    };
  }, [needsBilling, loading, error, workspace?.account.revision]);
  const trialExpired = commercialStatus === "trial_expired";
  const panelAmount = subscriptionActive
    ? `$${((billingSummary.paidCapacity * billingSummary.unitAmountCents) / 100).toFixed(billingSummary.unitAmountCents % 100 === 0 ? 0 : 2)}`
    : monthly;
  const subscription = panelBadge && (
    <aside className="subscription-panel" aria-label="Subscription summary">
      <div className="panel-heading">
        <h2>Commercial licensing</h2>
        <span className={panelBadge.tone}>{panelBadge.label}</span>
      </div>
      <div className="panel-summary">
        <p className="panel-price">
          {panelAmount}{" "}
          <small>
            {subscriptionActive ? "/ month" : "/ month after purchase"}
          </small>
        </p>
        <p className="panel-description">
          {subscriptionActive
            ? `${billingSummary.paidCapacity} paid seats × $5. Non-commercial installations are free.`
            : `${github.length} GitHub accounts × $5. Non-commercial installations are free.`}
        </p>
      </div>
      <div className="panel-accounting">
        <dl className="detail-lines">
          <div className="detail-line">
            <dt>Selected accounts</dt>
            <dd>{github.length}</dd>
          </div>
          <div className="detail-line">
            <dt>Paid subscription</dt>
            <dd>
              {subscriptionActive
                ? panelBadge.label
                : subscriptionExpired
                  ? "Expired"
                  : "Not subscribed"}
            </dd>
          </div>
          {subscriptionActive && billingSummary.reusableSeats > 0 && (
            <div className="detail-line">
              <dt>Reusable paid seats</dt>
              <dd>{billingSummary.reusableSeats}</dd>
            </div>
          )}
          {subscriptionActive && billingSummary.currentPeriodEnd ? (
            <div className="detail-line">
              <dt>
                {billingSummary.cancelAtPeriodEnd
                  ? "Paid through"
                  : "Next renewal"}
              </dt>
              <dd>
                {new Date(billingSummary.currentPeriodEnd).toLocaleDateString()}
              </dd>
            </div>
          ) : (
            trial?.trial_ends_at && (
              <div className="detail-line">
                <dt>Original trial ends</dt>
                <dd>{new Date(trial.trial_ends_at).toLocaleDateString()}</dd>
              </div>
            )
          )}
        </dl>
        <a className="button" href="#billing">
          {subscriptionActive || subscriptionExpired
            ? "Manage billing"
            : "View billing"}
        </a>
      </div>
      <hr className="panel-divider" />
      <div className="panel-scope">
        <NavIcon view="installations" />
        <div>
          <strong>Linked installations</strong>Each GitHub account is billed
          once across linked installations.
          <br />
          <a href="#installations">Manage installations</a>
        </div>
      </div>
    </aside>
  );
  return (
    <AccountFrame
      name={name}
      email={email}
      view={view}
      commercialRelevant={loading || Boolean(error) || commercialRelevant}
      accountPage
      mainRef={mainRef}
    >
      {error && (
        <div className="notice danger" role="alert">
          <div>
            <strong>Account state could not be confirmed</strong>
            {error}
          </div>
          <button onClick={() => void refresh()} disabled={loading}>
            Refresh saved account
          </button>
        </div>
      )}
      {loading && <p role="status">Loading your saved account…</p>}
      {notice && (
        <div className="toast" role="status">
          {notice}
        </div>
      )}
      {!loading && !error && workspace && (
        <>
          {needsBilling && (billingError || currentBilling?.staleReason) && (
            <div className="notice danger" role="alert">
              <div>
                Could not confirm commercial licensing. {billingError}{" "}
                <a href="#billing">Check billing</a>
              </div>
            </div>
          )}
          {view === "home" && (
            <AccountHome
              installations={installations}
              commercialStatus={commercialStatus}
            />
          )}
          {(view === "accounts" || view === "billing") &&
            !commercialRelevant && (
              <>
                <div className="page-heading">
                  <div>
                    <h1>{views[view]}</h1>
                    <p>
                      Commercial licensing becomes relevant when you connect a
                      commercial installation.
                    </p>
                  </div>
                </div>
                <a className="button" href="#home">
                  Back to Home
                </a>
              </>
            )}
          {view === "accounts" && commercialRelevant && (
            <>
              <div className="page-heading">
                <div>
                  <h1>Licensed accounts</h1>
                  <p>
                    Each GitHub account is licensed once across your commercial
                    installations. Non-commercial installations need no paid
                    assignments.
                  </p>
                </div>
                <button
                  className="primary heading-actions"
                  onClick={() => open({ kind: "add" })}
                >
                  + Add GitHub account
                </button>
              </div>
              {billingSummary &&
                !subscriptionActive &&
                !subscriptionExpired && (
                  <div className={trialExpired ? "notice danger" : "notice"}>
                    <div>
                      <strong>
                        {trialExpired
                          ? "Your original 14-day trial has ended"
                          : commercialStatus === "trial_active"
                            ? billingSummary.trial.trial_ends_at
                              ? `Trial ends ${new Date(billingSummary.trial.trial_ends_at).toLocaleDateString()}`
                              : "Trial active"
                            : "Your first commercial review starts the 14-day trial"}
                      </strong>
                      {trialExpired
                        ? github.length
                          ? "Review your selected accounts before subscribing."
                          : "Add a GitHub account above, then continue to Billing to subscribe."
                        : "All accounts can review during the trial. This list selects who will be licensed after purchase. No card is required to try MAR."}
                    </div>
                    {trialExpired && github.length > 0 && (
                      <a className="button primary" href="#billing">
                        Continue to subscribe
                      </a>
                    )}
                  </div>
                )}
              <div className="accounts-layout">
                <section className="table-section">
                  <div className="table-frame">
                    <div className="table-toolbar">
                      <div className="table-title">
                        GitHub accounts{" "}
                        <span className="count-label">{github.length}</span>
                      </div>
                      <label className="filter-field">
                        <span className="sr-only">Filter GitHub accounts</span>
                        <input
                          type="search"
                          placeholder="Filter accounts"
                          value={filter}
                          onChange={(event) => setFilter(event.target.value)}
                        />
                      </label>
                    </div>
                    <table
                      className="account-table licensed-table"
                      aria-label="Selected GitHub accounts"
                    >
                      <thead>
                        <tr>
                          <th className="name-column" scope="col">
                            Name
                          </th>
                          <th className="handle-column" scope="col">
                            GitHub account
                          </th>
                          <th scope="col">Public email</th>
                          <th className="status-column" scope="col">
                            Status
                          </th>
                          <th className="action-column" scope="col">
                            <span className="sr-only">Actions</span>
                          </th>
                        </tr>
                      </thead>
                      <tbody>
                        {filtered.map((item) => (
                          <tr key={item.id}>
                            <td className="account-name">
                              {item.name ?? item.login}
                            </td>
                            <td className="account-handle">
                              <strong>@{item.login}</strong>
                            </td>
                            <td className="account-email">
                              {item.email ?? (
                                <span className="muted">Not public</span>
                              )}
                            </td>
                            <td className="account-status">
                              <span className="row-status selected">
                                Selected
                              </span>
                            </td>
                            <td className="row-action">
                              <button
                                aria-label={`Remove ${item.login}`}
                                onClick={() =>
                                  open({ kind: "remove", profile: item })
                                }
                              >
                                Remove
                              </button>
                            </td>
                          </tr>
                        ))}
                        {!filtered.length && (
                          <tr>
                            <td colSpan={5} className="no-results">
                              {github.length
                                ? "No accounts match this filter."
                                : "No accounts selected."}
                            </td>
                          </tr>
                        )}
                      </tbody>
                    </table>
                    <div className="table-footer">
                      {filter
                        ? `${filtered.length} matching · ${github.length} selected`
                        : `${github.length} selected`}{" "}
                      ·{" "}
                      {commercialStatus === "trial_active"
                        ? "Trial active (no card required)."
                        : trialExpired
                          ? "Original trial ended."
                          : (panelBadge?.label ?? "License unconfirmed")}
                    </div>
                  </div>
                  <details className="help-disclosure">
                    <summary>Which accounts count?</summary>
                    <p>
                      Each GitHub PR author account counts once, whether used by
                      a person, an agent or a service. Genuine Dependabot
                      reviews do not need a paid seat. Only publicly available
                      profile information appears here.
                    </p>
                  </details>
                </section>
                {subscription ?? (
                  <div>
                    <a className="button" href="#billing">
                      View billing
                    </a>
                  </div>
                )}
              </div>
            </>
          )}
          {view === "billing" && commercialRelevant && (
            <>
              <div className="page-heading">
                <div>
                  <h1>Billing</h1>
                  <p>
                    One subscription across your commercial installations.
                    Non-commercial installations are free.
                  </p>
                </div>
              </div>
              {renderBillingContent({
                accountId: workspace.account.id,
                accountRevision: workspace.account.revision,
                selectedAccounts: github,
                trial,
                onWorkspaceChanged: () => refresh({ silent: true }),
                initialBilling: currentBilling,
                onBillingChanged: setBillingSummary,
              })}
            </>
          )}
          {view === "installations" && (
            <section className="installations-view">
              <div className="page-heading">
                <div>
                  <h1>Installations</h1>
                  <p>
                    Open a workspace or check the status of an AWS installation.
                  </p>
                </div>
                <a className="button" href="/install">
                  Install MAR
                </a>
              </div>
              <Installations
                commercialStatus={commercialStatus}
                initial={installations}
                onChange={setInstallations}
                selectedSeats={github.length}
                commercialRelevant={commercialRelevant}
                onNotice={setNotice}
              />
              <p className="installations-note">
                Source code, PRs, reviews and provider credentials stay in your
                installations. This website holds installation licensing and
                public GitHub selections.
              </p>
            </section>
          )}
          {view === "account" && (
            <>
              <div className="page-heading">
                <div>
                  <h1>Account settings</h1>
                  <p>
                    One MAR account can manage both commercial and
                    non-commercial installations.
                  </p>
                </div>
              </div>
              <div className="settings-list">
                <section className="setting-row">
                  <div>
                    <h2>Installation use</h2>
                    <p>
                      Commercial or non-commercial use is saved separately for
                      each installation. Changes retain your selected GitHub
                      accounts and original commercial trial dates.
                    </p>
                  </div>
                  <a className="button" href="#installations">
                    Manage installations
                  </a>
                </section>
                <section className="setting-row">
                  <div>
                    <h2>Signed-in account</h2>
                    <p>{email ?? name}</p>
                  </div>
                </section>
                <section className="setting-row">
                  <div>
                    <h2>Delete MAR account</h2>
                    <p>
                      Permanently delete your MAR website account and saved
                      GitHub selections. Disconnect connected installations,
                      remove unfinished setups, and end any active subscription
                      first. Customer AWS resources and review history remain in
                      your AWS account.
                    </p>
                  </div>
                  <button
                    type="button"
                    className="danger-button"
                    onClick={() => open({ kind: "delete_account" })}
                  >
                    Delete account
                  </button>
                </section>
              </div>
            </>
          )}
        </>
      )}
      <dialog
        ref={dialogRef}
        aria-labelledby="account-dialog-title"
        onCancel={(event) => {
          if (busy) event.preventDefault();
          else setDialog(null);
        }}
      >
        {dialog && (
          <>
            <div className="dialog-header">
              <h2 id="account-dialog-title">
                {dialog.kind === "add"
                  ? "Add GitHub account"
                  : dialog.kind === "remove"
                    ? `Remove @${dialog.profile.login}?`
                    : "Delete MAR account?"}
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
            {dialog.kind === "add" && (
              <>
                <p className="muted">
                  Look up a public GitHub profile, then confirm the account you
                  want to select.
                </p>
                <form className="lookup-form" onSubmit={lookup}>
                  <label htmlFor="github-login">GitHub username</label>
                  <input
                    id="github-login"
                    type="text"
                    maxLength={40}
                    value={login}
                    required
                    autoComplete="off"
                    onChange={(event) => {
                      setLogin(event.target.value);
                      setProfile(null);
                    }}
                    disabled={busy}
                  />
                  <button disabled={busy}>
                    {busy ? "Checking…" : "Look up account"}
                  </button>
                </form>
                {profile && (
                  <div className="profile">
                    <span className="avatar" aria-hidden="true">
                      {profile.login[0].toUpperCase()}
                    </span>
                    <div>
                      <strong>{profile.name ?? profile.login}</strong>
                      <p>
                        @{profile.login}
                        <br />
                        {profile.email ?? "Email not public"}
                      </p>
                    </div>
                  </div>
                )}
                <p className="dialog-note">
                  Selecting saves the account for a future subscription. It does
                  not charge you or start the trial.
                </p>
              </>
            )}
            {dialog.kind === "remove" && (
              <p className="muted">
                This removes it from your selected accounts. No subscription has
                been purchased. Your installation setup and review history are
                retained.
              </p>
            )}
            {dialog.kind === "delete_account" && (
              <>
                {activeInstallations.length > 0 ? (
                  <div className="field-error" role="alert">
                    Disconnect connected installations and remove unfinished
                    setups before deleting your MAR account.{" "}
                    <a href="#installations" onClick={() => setDialog(null)}>
                      Manage installations
                    </a>
                  </div>
                ) : (
                  <>
                    <p className="muted">
                      This permanently deletes your MAR website account, saved
                      GitHub selections, and sign-in profile. Any customer AWS
                      installations and review history remain in your AWS
                      account.
                    </p>
                    <label className="checkbox">
                      <input
                        type="checkbox"
                        checked={deleteConfirmed}
                        disabled={busy}
                        onChange={(event) =>
                          setDeleteConfirmed(event.target.checked)
                        }
                      />
                      I understand this permanently deletes my MAR account and
                      cannot be undone.
                    </label>
                  </>
                )}
              </>
            )}
            {dialogError && (
              <div className="field-error" role="alert">
                {dialogError}
                <div className="actions">
                  <button
                    disabled={busy || loading}
                    onClick={async () => {
                      await refresh();
                      setDialog(null);
                    }}
                  >
                    Refresh saved account
                  </button>
                </div>
              </div>
            )}
            <div className="dialog-actions">
              <button disabled={busy} onClick={() => setDialog(null)}>
                Cancel
              </button>
              {dialog.kind === "add" && (
                <button
                  className="primary"
                  disabled={busy || !profile}
                  onClick={() =>
                    profile &&
                    void mutate(
                      "/github/add",
                      { login: profile.login, id: profile.id },
                      `@${profile.login} is selected. ${
                        trial?.status === "trial_active"
                          ? "Trial is active; no card required."
                          : trial?.status === "trial_expired"
                            ? "Your original trial has ended."
                            : "No payment or trial started."
                      }`,
                    )
                  }
                >
                  Select account
                </button>
              )}
              {dialog.kind === "remove" && (
                <button
                  className="danger-button"
                  disabled={busy}
                  onClick={() =>
                    void mutate(
                      "/github/remove",
                      { id: dialog.profile.id },
                      `@${dialog.profile.login} removed from selected accounts.`,
                    )
                  }
                >
                  Remove account
                </button>
              )}
              {dialog.kind === "delete_account" && (
                <button
                  className="danger-button"
                  disabled={
                    busy || activeInstallations.length > 0 || !deleteConfirmed
                  }
                  onClick={() => void deleteAccount()}
                >
                  {busy ? "Deleting…" : "Delete MAR account"}
                </button>
              )}
            </div>
          </>
        )}
      </dialog>
    </AccountFrame>
  );
}
