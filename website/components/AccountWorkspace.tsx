"use client";

import { SignOutButton } from "@clerk/nextjs";
import Installations from "./Installations";
import type { License } from "../lib/licensing";
import { readJSONResponse } from "../lib/client-response";
import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type FormEvent,
} from "react";
import type {
  AccountUse,
  AccountWorkspace as Workspace,
  GitHubAccount,
} from "../lib/account";

const views = {
  accounts: "Licensed accounts",
  billing: "Billing",
  installations: "Installations",
  account: "Account settings",
} as const;
type View = keyof typeof views;
type DialogState =
  | { kind: "add" }
  | { kind: "remove"; profile: GitHubAccount }
  | { kind: "use"; use: AccountUse };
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
        ? typeof value.license?.status === "string"
        : path === "/github/lookup"
          ? Number.isSafeInteger(value.profile?.id) &&
            typeof value.profile?.login === "string"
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
function NavIcon({ view }: { view: View }) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true">
      {view === "accounts" ? (
        <>
          <path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2M16 3a4 4 0 0 1 0 8M22 21v-2a4 4 0 0 0-3-3.87" />
          <circle cx="9" cy="7" r="4" />
        </>
      ) : view === "billing" ? (
        <>
          <rect x="2" y="4" width="20" height="16" rx="2" />
          <path d="M2 10h20M6 15h3" />
        </>
      ) : view === "installations" ? (
        <>
          <rect x="3" y="3" width="18" height="7" rx="2" />
          <rect x="3" y="14" width="18" height="7" rx="2" />
        </>
      ) : (
        <>
          <circle cx="12" cy="8" r="4" />
          <path d="M4 21v-3a8 8 0 0 1 16 0v3" />
        </>
      )}
    </svg>
  );
}

export default function AccountWorkspace({
  name,
  email,
}: {
  name: string;
  email: string | null;
}) {
  const [workspace, setWorkspace] = useState<Workspace | null>(null);
  const [license, setLicense] = useState<License | null>(null);
  const [view, setView] = useState<View>("accounts");
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [filter, setFilter] = useState("");
  const [dialog, setDialog] = useState<DialogState | null>(null);
  const [dialogError, setDialogError] = useState("");
  const [login, setLogin] = useState("");
  const [profile, setProfile] = useState<GitHubAccount | null>(null);
  const [confirmed, setConfirmed] = useState(false);
  const dialogRef = useRef<HTMLDialogElement>(null);
  const mainRef = useRef<HTMLElement>(null);
  const refresh = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const [saved, licensing] = await Promise.all([
        request(),
        request("/license"),
      ]);
      setWorkspace(saved);
      setLicense(licensing.license);
    } catch (failure) {
      setError(message(failure));
      setLicense(null);
    } finally {
      setLoading(false);
    }
  }, []);
  useEffect(() => {
    void refresh();
  }, [refresh]);
  useEffect(() => {
    const navigate = () => {
      const hash = window.location.hash.slice(1);
      setView(Object.hasOwn(views, hash) ? (hash as View) : "accounts");
    };
    navigate();
    window.addEventListener("hashchange", navigate);
    return () => window.removeEventListener("hashchange", navigate);
  }, []);
  useEffect(() => {
    if (dialog) dialogRef.current?.showModal();
    else dialogRef.current?.close();
  }, [dialog]);
  function open(next: DialogState) {
    setDialogError("");
    setProfile(null);
    setLogin("");
    setConfirmed(false);
    setDialog(next);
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
      await refresh();
      setDialog(null);
      setNotice(success);
    } catch (failure) {
      setDialogError(message(failure));
    } finally {
      setBusy(false);
    }
  }
  const use = workspace?.account.use;
  const github = workspace?.github ?? [];
  const filtered = github.filter((item) =>
    [item.name, item.login, item.email].some((value) =>
      value?.toLowerCase().includes(filter.toLowerCase()),
    ),
  );
  const monthly = `$${github.length * 5}`;
  const initials = name
    .split(/\s+/)
    .slice(0, 2)
    .map((part) => part[0])
    .join("")
    .toUpperCase();
  const status =
    use === "noncommercial"
      ? "Free non-commercial"
      : use === "commercial"
        ? license?.status === "trial_active"
          ? "Trial active"
          : license?.status === "trial_expired"
            ? "Trial expired"
            : "Trial not started"
        : "Choose use";
  const subscription = (
    <aside className="subscription-panel" aria-label="Subscription summary">
      <div className="panel-heading">
        <h2>Subscription</h2>
        <span className="pill neutral">{status}</span>
      </div>
      <div className="panel-summary">
        <p className="panel-price">
          {use === "noncommercial" ? "$0" : monthly}{" "}
          <small>/ month{use === "commercial" ? " after purchase" : ""}</small>
        </p>
        <p className="panel-description">
          {use === "noncommercial"
            ? "Non-commercial use · full product"
            : `${github.length} GitHub accounts × $5`}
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
            <dd>None</dd>
          </div>
          {license?.trial_ends_at && (
            <div className="detail-line">
              <dt>Original trial ends</dt>
              <dd>{new Date(license.trial_ends_at).toLocaleDateString()}</dd>
            </div>
          )}
        </dl>
        <a className="button" href="#billing">
          View billing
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
    <div className="account-workspace">
      <aside className="sidebar">
        <a className="brand" href="/">
          <img src="/logo.svg" width="36" height="36" alt="" />
          <span>
            multi-agent
            <br />
            reviewer
          </span>
        </a>
        <div className="workspace-identity">
          <span className="workspace-mark" aria-hidden="true">
            {initials}
          </span>
          <div>
            <strong>{name}</strong>
            <span>MAR account</span>
          </div>
        </div>
        <nav className="app-nav" aria-label="Account navigation">
          <span className="nav-label">Workspace</span>
          {(Object.keys(views) as View[]).map((item) => (
            <a
              key={item}
              href={`#${item}`}
              aria-current={view === item ? "page" : undefined}
              onClick={() => setTimeout(() => mainRef.current?.focus(), 0)}
            >
              <NavIcon view={item} />
              {views[item]}
            </a>
          ))}
        </nav>
        <div className="sidebar-bottom">
          <p>
            Customer-owned infrastructure<span>Reviews run in your AWS.</span>
          </p>
        </div>
      </aside>
      <div className="workspace">
        <header className="workspace-header">
          <div className="breadcrumb">
            <span>{name}</span>
            <span className="breadcrumb-separator">/</span>
            <strong>{views[view]}</strong>
          </div>
          <span className="signed-in">
            <span className="user-mark" aria-hidden="true">
              {initials}
            </span>
            {name}
          </span>
        </header>
        <main id="main" tabIndex={-1} ref={mainRef}>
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
              {!use && (
                <div className="notice warning">
                  <div>
                    <strong>How will you use MAR?</strong>Your declaration
                    applies to every linked installation. Choosing commercial
                    use does not start a trial or charge you.
                  </div>
                  <div className="actions">
                    <button
                      className="primary"
                      onClick={() => open({ kind: "use", use: "commercial" })}
                    >
                      Commercial use
                    </button>
                    <button
                      onClick={() =>
                        open({ kind: "use", use: "noncommercial" })
                      }
                    >
                      Non-commercial use
                    </button>
                  </div>
                </div>
              )}
              {view === "accounts" && (
                <>
                  <div className="page-heading">
                    <div>
                      <h1>
                        {use === "noncommercial"
                          ? "GitHub account licensing"
                          : "Licensed accounts"}
                      </h1>
                      <p>
                        Account licensing is shared across all linked AWS
                        installations.
                      </p>
                    </div>
                    {use === "commercial" && (
                      <button
                        className="primary heading-actions"
                        onClick={() => open({ kind: "add" })}
                      >
                        + Add GitHub account
                      </button>
                    )}
                  </div>
                  {use === "commercial" && (
                    <div className="notice">
                      <div>
                        <strong>
                          {license?.status === "trial_expired"
                            ? "Your original 14-day trial has ended"
                            : license?.status === "trial_active"
                              ? `Trial ends ${new Date(license.trial_ends_at!).toLocaleDateString()}`
                              : "Your first commercial review starts the 14-day trial"}
                        </strong>
                        {license?.status === "trial_expired"
                          ? "Your original trial is retained. Checkout is not available in this preview yet."
                          : "All accounts can review during the trial. This list selects who will be licensed after purchase. No card is required to try MAR."}
                      </div>
                    </div>
                  )}
                  <div className="accounts-layout">
                    {use === "noncommercial" ? (
                      <section className="empty-state">
                        <h2>No account assignments required</h2>
                        <p>
                          Every GitHub account can review for non-commercial
                          use. Your previous selections are retained if you
                          switch back to commercial use.
                        </p>
                        <div className="actions">
                          <a className="button" href="#account">
                            Manage use declaration
                          </a>
                        </div>
                      </section>
                    ) : (
                      <section className="table-section">
                        <div className="table-frame">
                          <div className="table-toolbar">
                            <div className="table-title">
                              GitHub accounts{" "}
                              <span className="count-label">
                                {github.length}
                              </span>
                            </div>
                            <label className="filter-field">
                              <span className="sr-only">
                                Filter GitHub accounts
                              </span>
                              <input
                                type="search"
                                placeholder="Filter accounts"
                                value={filter}
                                onChange={(event) =>
                                  setFilter(event.target.value)
                                }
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
                            · No payment or trial has been started.
                          </div>
                        </div>
                        <details className="help-disclosure">
                          <summary>Which accounts count?</summary>
                          <p>
                            Each GitHub PR author account counts once, whether
                            used by a person, an agent or a service. Genuine
                            Dependabot reviews do not need a paid seat. Only
                            publicly available profile information appears here.
                          </p>
                        </details>
                      </section>
                    )}
                    {subscription}
                  </div>
                </>
              )}
              {view === "billing" && (
                <>
                  <div className="page-heading">
                    <div>
                      <h1>Billing</h1>
                      <p>One subscription across all linked installations.</p>
                    </div>
                  </div>
                  <div className="billing-layout">
                    <section className="billing-plan">
                      <div className="section-header">
                        <h2>
                          {use === "noncommercial"
                            ? "Free non-commercial"
                            : "Commercial subscription"}
                        </h2>
                        <span className="pill neutral">{status}</span>
                      </div>
                      <div className="section-body">
                        <p className="billing-amount">
                          {use === "noncommercial" ? "$0" : monthly}{" "}
                          <small>
                            / month
                            {use === "commercial" ? " after purchase" : ""}
                          </small>
                        </p>
                        <p className="plan-description">
                          {use === "noncommercial"
                            ? "The full product. No subscription required."
                            : `${github.length} GitHub accounts × $5. Your trial never charges automatically.`}
                        </p>
                        {use === "commercial" && (
                          <>
                            <div className="actions">
                              <button className="primary" disabled>
                                Subscribe · {monthly} / month
                              </button>
                              <a className="button" href="#accounts">
                                Manage licensed accounts
                              </a>
                            </div>
                            <p className="footnote">
                              Checkout is not available yet. Your selections are
                              saved; no payment is collected.
                            </p>
                          </>
                        )}
                      </div>
                    </section>
                    <section className="billing-details">
                      <h2>Subscription estimate</h2>
                      <div className="bill-line">
                        <span>Selected accounts</span>
                        <strong>{github.length}</strong>
                      </div>
                      <div className="bill-line">
                        <span>Paid subscription</span>
                        <strong>None</strong>
                      </div>
                      <p className="footnote">
                        New paid seats are prorated. Reductions apply at
                        renewal, with no unused-time refund or credit.
                      </p>
                    </section>
                  </div>
                </>
              )}
              {view === "installations" && (
                <>
                  <div className="page-heading">
                    <div>
                      <h1>Connected installations</h1>
                      <p>
                        Each GitHub account is licensed once across linked
                        installations.
                      </p>
                    </div>
                  </div>
                  <Installations />
                  <p className="installations-note">
                    Source code, PRs, reviews and provider credentials stay in
                    your installations. This website holds account licensing and
                    public GitHub selections.
                  </p>
                </>
              )}
              {view === "account" && (
                <>
                  <div className="page-heading">
                    <div>
                      <h1>Account settings</h1>
                      <p>
                        Your declaration applies to every linked installation.
                      </p>
                    </div>
                  </div>
                  <div className="settings-list">
                    <section className="setting-row">
                      <div>
                        <h2>
                          {use === "noncommercial"
                            ? "Non-commercial use"
                            : use === "commercial"
                              ? "Commercial use"
                              : "Use declaration"}
                        </h2>
                        <p>
                          Commercial use requires a subscription after the
                          trial. Changing use preserves account selections and
                          original trial dates.
                        </p>
                      </div>
                      <button
                        onClick={() =>
                          open({
                            kind: "use",
                            use:
                              use === "commercial"
                                ? "noncommercial"
                                : "commercial",
                          })
                        }
                      >
                        Change use
                      </button>
                    </section>
                    <section className="setting-row">
                      <div>
                        <h2>Signed-in account</h2>
                        <p>{email ?? name}</p>
                      </div>
                      <SignOutButton redirectUrl="/">
                        <button>Sign out</button>
                      </SignOutButton>
                    </section>
                  </div>
                </>
              )}
            </>
          )}
        </main>
      </div>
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
                    : dialog.use === "noncommercial"
                      ? "Use MAR non-commercially?"
                      : "Use MAR commercially?"}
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
            {dialog.kind === "use" && (
              <>
                <p className="muted">
                  This declaration applies to every linked installation in your
                  MAR account.
                </p>
                {dialog.use === "noncommercial" ? (
                  <label className="checkbox">
                    <input
                      type="checkbox"
                      checked={confirmed}
                      disabled={busy}
                      onChange={(event) => setConfirmed(event.target.checked)}
                    />
                    I confirm that all linked installations will be used only
                    for non-commercial purposes.
                  </label>
                ) : (
                  <p>
                    Commercial use is $5 per licensed GitHub account / month
                    after the once-per-account 14-day trial. No automatic
                    purchase.
                  </p>
                )}
                <p className="muted">
                  Your account selections and original trial dates are retained.
                </p>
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
                      `@${profile.login} is selected. No payment or trial started.`,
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
              {dialog.kind === "use" && (
                <button
                  className="primary"
                  disabled={
                    busy || (dialog.use === "noncommercial" && !confirmed)
                  }
                  onClick={() =>
                    void mutate(
                      "/use",
                      { use: dialog.use, confirmed: true },
                      "Use declaration saved. No payment or trial started.",
                    )
                  }
                >
                  Confirm{" "}
                  {dialog.use === "noncommercial"
                    ? "non-commercial"
                    : "commercial"}{" "}
                  use
                </button>
              )}
            </div>
          </>
        )}
      </dialog>
    </div>
  );
}
