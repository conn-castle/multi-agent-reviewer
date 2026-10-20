"use client";

import { SignOutButton } from "@clerk/nextjs";
import Installations, {
  validInstallations,
  type Installation,
} from "./Installations";
import AccountHome from "./AccountHome";
import type { AccountTrial } from "../lib/licensing";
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

const views = {
  home: "Home",
  installations: "Installations",
  accounts: "Licensed accounts",
  billing: "Billing",
  account: "Account settings",
} as const;
type View = keyof typeof views;
type DialogState = { kind: "add" } | { kind: "remove"; profile: GitHubAccount };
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
      {view === "home" ? (
        <path d="m3 10 9-7 9 7v10H3ZM9 20v-7h6v7" />
      ) : view === "accounts" ? (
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
  const [profileOpen, setProfileOpen] = useState(false);
  const profileRef = useRef<HTMLDivElement>(null);
  const profileButtonRef = useRef<HTMLButtonElement>(null);
  const dialogRef = useRef<HTMLDialogElement>(null);
  const mainRef = useRef<HTMLElement>(null);
  const refresh = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const [saved, licensing, linked] = await Promise.all([
        request(),
        request("/license"),
        request("/installations"),
      ]);
      setWorkspace(saved);
      setTrial(licensing.trial);
      setInstallations(linked.installations);
    } catch (failure) {
      setError(message(failure));
      setTrial(null);
    } finally {
      setLoading(false);
    }
  }, []);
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
    if (dialog) dialogRef.current?.showModal();
    else dialogRef.current?.close();
  }, [dialog]);
  useEffect(() => {
    if (!profileOpen) return;
    const dismissOutside = (event: Event) => {
      if (!profileRef.current?.contains(event.target as Node))
        setProfileOpen(false);
    };
    const dismissEscape = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        setProfileOpen(false);
        profileButtonRef.current?.focus();
      }
    };
    document.addEventListener("pointerdown", dismissOutside);
    document.addEventListener("focusin", dismissOutside);
    document.addEventListener("keydown", dismissEscape);
    return () => {
      document.removeEventListener("pointerdown", dismissOutside);
      document.removeEventListener("focusin", dismissOutside);
      document.removeEventListener("keydown", dismissEscape);
    };
  }, [profileOpen]);
  function open(next: DialogState) {
    setDialogError("");
    setProfile(null);
    setLogin("");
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
      setDialog(null);
      setNotice(success);
    } catch (failure) {
      setDialogError(message(failure));
    } finally {
      setBusy(false);
    }
  }
  const github = workspace?.github ?? [];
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
  // Checkout is not implemented; selected accounts are not paid seats.
  const billedSeats = 0;
  const initials = name
    .split(/\s+/)
    .slice(0, 2)
    .map((part) => part[0])
    .join("")
    .toUpperCase();
  const status =
    trial?.status === "trial_active"
      ? "Trial active"
      : trial?.status === "trial_expired"
        ? "Trial expired"
        : "Trial not started";
  const subscription = (
    <aside className="subscription-panel" aria-label="Subscription summary">
      <div className="panel-heading">
        <h2>Commercial licensing</h2>
        <span className="pill neutral">{status}</span>
      </div>
      <div className="panel-summary">
        <p className="panel-price">
          {monthly} <small>/ month after purchase</small>
        </p>
        <p className="panel-description">
          {github.length} GitHub accounts × $5. Non-commercial installations are
          free.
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
          {trial?.trial_ends_at && (
            <div className="detail-line">
              <dt>Original trial ends</dt>
              <dd>{new Date(trial.trial_ends_at).toLocaleDateString()}</dd>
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
          {(Object.keys(views) as View[])
            .filter(
              (item) =>
                loading ||
                error ||
                commercialRelevant ||
                !["accounts", "billing"].includes(item),
            )
            .map((item) => (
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
          <div className="account-session" ref={profileRef}>
            <button
              type="button"
              className="profile-trigger"
              ref={profileButtonRef}
              aria-expanded={profileOpen}
              aria-controls="account-profile"
              onClick={() => setProfileOpen(!profileOpen)}
            >
              <span className="user-mark" aria-hidden="true">
                <span>{initials}</span>
              </span>
              <span className="profile-name">{name}</span>
              <svg
                className="profile-chevron"
                viewBox="0 0 16 16"
                aria-hidden="true"
              >
                <path d="m4 6 4 4 4-4" />
              </svg>
            </button>
            <div
              id="account-profile"
              className="profile-popup"
              hidden={!profileOpen}
            >
              {email && <p className="profile-email">{email}</p>}
              <SignOutButton redirectUrl="/">
                <button type="button">Sign out</button>
              </SignOutButton>
            </div>
          </div>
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
              {view === "home" && <AccountHome installations={installations} />}
              {(view === "accounts" || view === "billing") &&
                !commercialRelevant && (
                  <>
                    <div className="page-heading">
                      <div>
                        <h1>{views[view]}</h1>
                        <p>
                          Commercial licensing becomes relevant when you connect
                          a commercial installation.
                        </p>
                      </div>
                    </div>
                    <a className="button" href="#home">
                      Continue setup
                    </a>
                  </>
                )}
              {view === "accounts" && commercialRelevant && (
                <>
                  <div className="page-heading">
                    <div>
                      <h1>Licensed accounts</h1>
                      <p>
                        Each GitHub account is licensed once across your
                        commercial installations. Non-commercial installations
                        need no paid assignments.
                      </p>
                    </div>
                    <button
                      className="primary heading-actions"
                      onClick={() => open({ kind: "add" })}
                    >
                      + Add GitHub account
                    </button>
                  </div>
                  <div className="notice">
                    <div>
                      <strong>
                        {trial?.status === "trial_expired"
                          ? "Your original 14-day trial has ended"
                          : trial?.status === "trial_active"
                            ? `Trial ends ${new Date(trial.trial_ends_at!).toLocaleDateString()}`
                            : "Your first commercial review starts the 14-day trial"}
                      </strong>
                      {trial?.status === "trial_expired"
                        ? "Your original trial is retained. Checkout is not available in this preview yet."
                        : "All accounts can review during the trial. This list selects who will be licensed after purchase. No card is required to try MAR."}
                    </div>
                  </div>
                  <div className="accounts-layout">
                    <section className="table-section">
                      <div className="table-frame">
                        <div className="table-toolbar">
                          <div className="table-title">
                            GitHub accounts{" "}
                            <span className="count-label">{github.length}</span>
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
                    {subscription}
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
                  <div className="billing-layout">
                    <section className="billing-plan">
                      <div className="section-header">
                        <h2>Commercial subscription</h2>
                        <span className="pill neutral">{status}</span>
                      </div>
                      <div className="section-body">
                        <p className="billing-amount">
                          {monthly} <small>/ month after purchase</small>
                        </p>
                        <p className="plan-description">
                          {github.length} GitHub accounts × $5. Your trial never
                          charges automatically.
                        </p>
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
                <section className="installations-view">
                  <div className="page-heading">
                    <div>
                      <h1>Installations</h1>
                      <p>
                        Manage MAR in your AWS accounts. Open an installation or
                        pick up where you left off.
                      </p>
                    </div>
                    <a className="button" href="/install">
                      Install MAR
                    </a>
                  </div>
                  <Installations
                    initial={installations}
                    onChange={setInstallations}
                    selectedSeats={github.length}
                    billedSeats={billedSeats}
                  />
                  <p className="installations-note">
                    Source code, PRs, reviews and provider credentials stay in
                    your installations. This website holds installation
                    licensing and public GitHub selections.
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
                          Commercial or non-commercial use is saved separately
                          for each installation. Changes retain your selected
                          GitHub accounts and original commercial trial dates.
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
                  : `Remove @${dialog.profile.login}?`}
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
            </div>
          </>
        )}
      </dialog>
    </div>
  );
}
