import {
  Component,
  createContext,
  useContext,
  useEffect,
  useEffectEvent,
  useId,
  useRef,
  useState,
  type ErrorInfo,
  type ReactNode,
} from "react";
import { createRoot } from "react-dom/client";
import { createPortal } from "react-dom";
import { InfrastructureStartup } from "./InfrastructureStartup";
import { updateNotice } from "../../lib/installation-details";
import { estimatedProgress } from "../../lib/estimated-progress";
import {
  APIError,
  REVIEW_HISTORY_DEADLINE,
  request,
  requestReviewHistory,
  reviewHistoryTimeout,
  ReviewHistoryTimeout,
  providerKey,
  relativeTime,
  type Workspace,
  type ReviewSummary,
  type ReviewList,
  type ReviewDetailData,
  type PullRequest,
  type ConnectionFlow,
} from "./api";

type IconName =
  | "reviews"
  | "providers"
  | "agents"
  | "repositories"
  | "settings"
  | "arrow"
  | "chevron"
  | "search"
  | "check"
  | "clock"
  | "close"
  | "cloud"
  | "external"
  | "alert"
  | "branch"
  | "menu"
  | "plus"
  | "shield";
function Icon({
  name,
  className = "",
}: {
  name: IconName;
  className?: string;
}) {
  const paths: Record<IconName, ReactNode> = {
    reviews: (
      <>
        <path d="M8 3h11a2 2 0 0 1 2 2v11a2 2 0 0 1-2 2h-5l-5 4v-4H5a2 2 0 0 1-2-2V8" />
        <path d="M7 3v8M3 7h8M13 7h4M8 13h9" />
      </>
    ),
    providers: (
      <>
        <path d="m9 15 6-6M8 6l3 3-5 5-3-3ZM16 18l-3-3 5-5 3 3ZM5 9 2 6M8 6 5 3M16 18l3 3M19 15l3 3" />
      </>
    ),
    agents: (
      <>
        <rect x="4" y="6" width="16" height="14" rx="4" />
        <path d="M12 3v3M8 11v2M16 11v2M9 16h6M1 11v4M23 11v4" />
      </>
    ),
    repositories: (
      <>
        <path d="M5 3h14v18H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2ZM3 17h16M8 3v9l3-2 3 2V3" />
      </>
    ),
    settings: (
      <>
        <path d="M4 6h16M4 12h16M4 18h16" />
        <circle cx="9" cy="6" r="2" />
        <circle cx="16" cy="12" r="2" />
        <circle cx="8" cy="18" r="2" />
      </>
    ),
    arrow: <path d="M4 12h16m-6-6 6 6-6 6" />,
    chevron: <path d="m9 5 7 7-7 7" />,
    search: (
      <>
        <circle cx="10.5" cy="10.5" r="6.5" />
        <path d="m16 16 5 5" />
      </>
    ),
    check: <path d="m5 12 4 4L19 6" />,
    clock: (
      <>
        <circle cx="12" cy="12" r="9" />
        <path d="M12 7v5l3 2" />
      </>
    ),
    close: <path d="m6 6 12 12M18 6 6 18" />,
    cloud: (
      <path d="M7 19a5 5 0 1 1 .5-10A7 7 0 0 1 21 12a3.5 3.5 0 0 1-1 7Z" />
    ),
    external: (
      <>
        <path d="M14 3h7v7M21 3 10 14" />
        <path d="M10 3H5a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-5" />
      </>
    ),
    alert: (
      <>
        <path d="m12 3 10 18H2ZM12 9v4" />
        <path d="M12 17h.01" />
      </>
    ),
    branch: (
      <>
        <circle cx="6" cy="5" r="2" />
        <circle cx="18" cy="6" r="2" />
        <circle cx="6" cy="19" r="2" />
        <path d="M6 7v10M6 14h5a7 7 0 0 0 7-6" />
      </>
    ),
    menu: <path d="M4 6h16M4 12h16M4 18h16" />,
    plus: <path d="M12 5v14M5 12h14" />,
    shield: (
      <>
        <path d="m12 3 8 3v6c0 4-8 9-8 9s-8-5-8-9V6Z" />
        <path d="m8 12 3 3 5-6" />
      </>
    ),
  };
  return (
    <svg
      className={`icon ${className}`}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.65"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      {paths[name]}
    </svg>
  );
}

const providerNames = ["Codex", "Claude", "Antigravity", "Grok", "Muse"];
const WorkspaceContext = createContext<Workspace | null>(null);
const WorkspaceActionsContext = createContext<{
  refreshModels: () => Promise<void>;
  checkModels: () => Promise<void>;
} | null>(null);
function useWorkspace() {
  const value = useContext(WorkspaceContext);
  if (!value) throw new Error("Workspace is not loaded.");
  return value;
}
function workspaceName(workspace: Workspace) {
  return workspace.identity.Account
    ? `MAR · ${workspace.identity.Account}`
    : "Your MAR workspace";
}
const providerAssets: Record<string, string> = {
  Codex: "openai-mark.svg",
  Claude: "claude-mark.svg",
  Antigravity: "antigravity-mark.svg",
  Grok: "grok-mark.svg",
  Muse: "muse.webp",
};
function ProviderMark({ name }: { name: string }) {
  return (
    <span
      className={`provider-mark provider-${name.toLowerCase()}`}
      title={name}
    >
      <img src={`/assets/providers/${providerAssets[name]}`} alt={name} />
    </span>
  );
}
function ProviderStack({ names = providerNames }: { names?: string[] }) {
  return (
    <span className="provider-stack" aria-label={names.join(", ")}>
      {names.map((n, i) => (
        <ProviderMark key={`${n}-${i}`} name={n} />
      ))}
    </span>
  );
}
type ReviewState = "running" | "complete" | "interrupted" | "queued";
function Status({
  state,
  children,
}: {
  state: ReviewState | "healthy";
  children?: ReactNode;
}) {
  const labels = {
    running: "In progress",
    complete: "Completed",
    interrupted: "Interrupted",
    queued: "Queued",
    healthy: "Ready for reviews",
  };
  return (
    <span className={`status status-${state}`}>
      <span
        className={state === "running" ? "status-spinner" : "status-dot"}
        aria-hidden="true"
      />
      {children || labels[state]}
    </span>
  );
}
type Review = ReviewSummary & { time: string; age: number };
function presentReview(review: ReviewSummary): Review {
  return {
    ...review,
    time: relativeTime(review.startedAt),
    age: Math.floor((Date.now() - Date.parse(review.startedAt)) / 86400000),
  };
}
const navItems = [
  { id: "reviews", label: "Reviews", icon: "reviews" },
  { id: "connections", label: "Connections", icon: "providers" },
  { id: "review-settings", label: "Review settings", icon: "agents" },
  { id: "repositories", label: "Repositories", icon: "repositories" },
  { id: "installation", label: "Installation", icon: "settings" },
] as const;
type DashboardView = (typeof navItems)[number]["id"];
type View = DashboardView | "setup";

function Modal({
  title,
  children,
  onClose,
  wide = false,
  repository = false,
}: {
  title: string;
  children: ReactNode;
  onClose: () => void;
  wide?: boolean;
  repository?: boolean;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const d = ref.current!;
    d.showModal();
    return () => d.close();
  }, []);
  return (
    <dialog
      ref={ref}
      className={`modal ${wide ? "drawer" : ""} ${repository ? "repository-modal" : ""}`}
      aria-label={title}
      onCancel={(event) => {
        event.stopPropagation();
        onClose();
      }}
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div className="modal-shell">
        <header className="modal-bar">
          <span>{title}</span>
          <button
            type="button"
            className="icon-button"
            onClick={onClose}
            aria-label="Close dialog"
          >
            <Icon name="close" />
          </button>
        </header>
        {children}
      </div>
    </dialog>
  );
}

function WorkspaceFooter() {
  const { update } = useWorkspace();
  return (
    <footer className="workspace-footer">
      <div>
        <span>Multi-Agent Reviewer</span>
        <div>Reviews run in your AWS account.</div>
      </div>
      <strong>
        Installed version{" "}
        <span>{update?.installed?.trim() || "unavailable"}</span>
      </strong>
    </footer>
  );
}

function InstallationAlerts() {
  const { update, accountWarning, user, owner } = useWorkspace();
  const notice = updateNotice(update);
  return (
    <>
      <span className="sr-only" aria-live="polite" aria-atomic="true">
        {[notice, accountWarning].filter(Boolean).join(". ")}
      </span>
      {(notice || accountWarning) && (
        <nav className="installation-alerts" aria-label="Installation alerts">
          {notice && (
            <a href={update?.url || "#installation"}>
              <Icon name="cloud" />
              {notice} <Icon name="arrow" />
            </a>
          )}
          {accountWarning && (
            <a href={user.id === owner.id ? "/license" : "#installation"}>
              <Icon name="alert" /> {accountWarning} <Icon name="arrow" />
            </a>
          )}
        </nav>
      )}
    </>
  );
}

function Shell({
  view,
  onNavigate,
  onInstallation,
  children,
  pendingCount,
  repository,
}: {
  repository: string | null;
  pendingCount?: number;
  view: DashboardView;
  onNavigate: (v: DashboardView) => void;
  onInstallation: () => void;
  children: ReactNode;
}) {
  const workspace = useWorkspace();
  const [mobileOpen, setMobileOpen] = useState(false);
  return (
    <div className={`app-shell ${mobileOpen ? "nav-open" : ""}`}>
      <a
        href="#main"
        className="skip-link"
        onClick={(event) => {
          event.preventDefault();
          document.getElementById("main")?.focus();
        }}
      >
        Skip to content
      </a>
      <aside className="sidebar" aria-label="Workspace sidebar">
        <a
          className="brand"
          href="#reviews"
          onClick={() => onNavigate("reviews")}
        >
          <img src="/assets/logo.svg" alt="" />
          <span>
            multi-agent
            <br />
            reviewer<span className="brand-label">WORKSPACE</span>
          </span>
        </a>
        <div className="workspace-switch">
          <span className="workspace-avatar">
            <Icon name="cloud" />
          </span>
          <div>
            <strong>{workspaceName(workspace)}</strong>
            <span>Self-hosted workspace</span>
          </div>
        </div>
        <div className="nav-section-label">WORKSPACE</div>
        <nav aria-label="Main navigation">
          {navItems
            .filter((n) => n.id !== "installation")
            .map((n) => (
              <a
                key={n.id}
                href={`#${n.id}`}
                aria-current={view === n.id ? "page" : undefined}
                onClick={() => {
                  onNavigate(n.id);
                  setMobileOpen(false);
                }}
              >
                <Icon name={n.icon} />
                <span>{n.label}</span>
                {n.id === "reviews" && pendingCount !== undefined && (
                  <span
                    className="nav-count"
                    title={`${pendingCount} running or queued in the review period`}
                  >
                    <span aria-hidden="true">
                      {pendingCount}
                      <span className="nav-count-unit"> active</span>
                    </span>
                    <span className="sr-only">
                      {pendingCount} running or queued in the review period
                    </span>
                  </span>
                )}
              </a>
            ))}
        </nav>
        <div className="sidebar-bottom">
          <button
            className="aws-identity"
            onClick={() => {
              onInstallation();
              setMobileOpen(false);
            }}
            aria-current={view === "installation" ? "page" : undefined}
          >
            <span className="aws-heading">
              <Icon name="cloud" />
              <strong>Your AWS account</strong>
              <Icon name="chevron" />
            </span>
            <span className="aws-account">
              {workspace.identity.Account || "Account unavailable"}{" "}
              <span>·</span> {workspace.identity.Region || "Region unavailable"}
            </span>
            <span className="aws-running">
              <span className="status-dot" />
              MAR is running here
            </span>
          </button>
          <div className="sidebar-footnote">
            <img src="/assets/logo.svg" alt="" />
            Your code. Your infrastructure.
          </div>
        </div>
      </aside>
      <div className="workspace">
        <header className="topbar">
          <div className="breadcrumb">
            <button
              className="icon-button mobile-toggle"
              onClick={() => setMobileOpen(!mobileOpen)}
              aria-expanded={mobileOpen}
              aria-label="Toggle navigation"
            >
              <Icon name="menu" />
            </button>
            <span>{workspaceName(workspace)}</span>
            <Icon name="chevron" />
            {repository ? (
              <>
                <a href="#repositories">Repositories</a>
                <Icon name="chevron" />
                <strong>{repository.split("/").pop()}</strong>
              </>
            ) : (
              <strong>{navItems.find((n) => n.id === view)!.label}</strong>
            )}
          </div>
          <div className="topbar-right">
            <form method="post" action="/auth/logout">
              <input type="hidden" name="csrf" value={workspace.csrf} />
              <button className="text-button">Sign out</button>
            </form>
            <button
              className="profile-avatar"
              onClick={onInstallation}
              aria-label="Workspace identity and administrator"
            >
              {workspace.user.login.slice(0, 2).toUpperCase()}
            </button>
          </div>
        </header>
        <InstallationAlerts />
        <main id="main" tabIndex={-1}>
          {children}
        </main>
        <WorkspaceFooter />
      </div>
    </div>
  );
}

function ActiveReviewCard({
  review,
  onOpen,
}: {
  review: Review;
  onOpen: () => void;
}) {
  const running = review.state === "running" || review.state === "queued";
  return (
    <button
      className={`active-card ${running ? "" : "attention-card"}`}
      onClick={onOpen}
    >
      <div className="active-card-top">
        <span className="eyebrow">
          <Icon name={running ? "clock" : "alert"} />
          {running ? "REVIEW IN PROGRESS" : "NEEDS ATTENTION"}
        </span>
        <Icon name="arrow" />
      </div>
      <h3>{review.title}</h3>
      <div className="card-repo">
        {review.repo}
        <span>#{review.number}</span>
      </div>
      <p className="attention-summary">{review.progress}</p>
      <div className="card-bottom">
        <span>{review.duration}</span>
        <span>{running ? "View progress" : "View recovery"} →</span>
      </div>
    </button>
  );
}

function ReviewsPage({
  reviews,
  onOpen,
  onNew,
  onInstallation,
  readiness,
  filters,
  onFilters,
  loading,
  failed,
  infrastructureStarted,
}: {
  loading: boolean;
  failed: boolean;
  infrastructureStarted: number | null;
  filters: { tab: string; search: string; repo: string; period: string };
  onFilters: (filters: {
    tab: string;
    search: string;
    repo: string;
    period: string;
  }) => void;
  readiness: { ready: boolean; message: string };
  reviews: Review[];
  onOpen: (r: Review) => void;
  onNew: () => void;
  onInstallation: () => void;
}) {
  const workspace = useWorkspace();
  const { tab, search, repo, period } = filters;
  const setTab = (value: string) => onFilters({ ...filters, tab: value });
  const setSearch = (value: string) => onFilters({ ...filters, search: value });
  const setRepo = (value: string) => onFilters({ ...filters, repo: value });
  const setPeriod = (value: string) => onFilters({ ...filters, period: value });
  const visible = reviews;
  const periodRef = useRef<HTMLSelectElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  // Only the default period or All time, with nothing else narrowing results.
  const unfiltered =
    tab === "all" &&
    !search &&
    repo === "all" &&
    (period === "7" || period === "all");
  // A failed or incomplete read can leave out reviews, so the rows shown are
  // not a total: the active count is unknown and the footer says how many
  // rows are shown. With no rows, nothing is reported as zero.
  const countUnknown = failed && !visible.length;
  return (
    <>
      <div className="page-heading">
        <div>
          <div className="heading-eyebrow">YOUR REVIEW WORKSPACE</div>
          <h1>Reviews</h1>
          <p className="review-account">
            GitHub account under review{" "}
            <strong>{workspace.githubReviewAccount}</strong>
          </p>
        </div>
        <button className="button button-primary" onClick={onNew}>
          <Icon name="plus" />
          Review a pull request
        </button>
      </div>
      <div className="readiness-line">
        <button onClick={onInstallation}>
          <Status state={readiness.ready ? "healthy" : "interrupted"}>
            {readiness.ready
              ? "Ready for reviews"
              : "Review setup needs attention"}
          </Status>
          <span className="readiness-description">{readiness.message}</span>
          <Icon name="chevron" />
        </button>
      </div>
      <section className="activity-section" aria-labelledby="activity-title">
        <div className="section-heading">
          <h2 id="activity-title">
            Happening now
            {!failed && (
              <>
                {" "}
                <span>
                  {
                    reviews.filter((review) => review.state !== "complete")
                      .length
                  }
                </span>
              </>
            )}
          </h2>
          <span>
            {countUnknown
              ? "Unavailable until review history can be read"
              : failed
                ? "Count unavailable while review status is incomplete"
                : "Not yet complete, within your current filters"}
          </span>
        </div>
        <div className="active-grid">
          {reviews
            .filter((r) => r.state !== "complete")
            .slice(0, 2)
            .map((r) => (
              <ActiveReviewCard
                key={r.id}
                review={r}
                onOpen={() => onOpen(r)}
              />
            ))}
        </div>
      </section>
      <section className="reviews-section" aria-labelledby="review-list-title">
        <div className="section-heading">
          <h2 id="review-list-title">Review activity</h2>
          <label className="period-select">
            <Icon name="clock" />
            <select
              ref={periodRef}
              aria-label="Review time period"
              value={period}
              onChange={(e) => setPeriod(e.target.value)}
            >
              <option value="7">Last 7 days</option>
              <option value="1">Last 24 hours</option>
              <option value="all">All time</option>
            </select>
            <Icon name="chevron" className="period-chevron" />
          </label>
        </div>
        <div className="review-list">
          <div className="tabs" role="tablist" aria-label="Review status">
            {[
              { id: "all", label: "All reviews" },
              { id: "running", label: "In progress" },
              { id: "attention", label: "Needs attention" },
            ].map((t, i) => (
              <button
                key={t.id}
                role="tab"
                id={`tab-${t.id}`}
                aria-controls="review-results"
                aria-selected={tab === t.id}
                tabIndex={tab === t.id ? 0 : -1}
                onClick={() => setTab(t.id)}
                onKeyDown={(e) => {
                  if (
                    ["ArrowRight", "ArrowLeft", "Home", "End"].includes(e.key)
                  ) {
                    e.preventDefault();
                    const n =
                      e.key === "Home"
                        ? 0
                        : e.key === "End"
                          ? 2
                          : (i + (e.key === "ArrowRight" ? 1 : 2)) % 3;
                    setTab(["all", "running", "attention"][n]);
                    document
                      .getElementById(
                        `tab-${["all", "running", "attention"][n]}`,
                      )
                      ?.focus();
                  }
                }}
              >
                {t.label}
              </button>
            ))}
          </div>
          <div className="filter-row">
            <label className="search-control">
              <Icon name="search" />
              <input
                ref={searchRef}
                aria-label="Search reviews"
                placeholder="Repository or PR number"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
              />
              {search && (
                <button
                  className="icon-button"
                  aria-label="Clear search"
                  onClick={() => setSearch("")}
                >
                  <Icon name="close" />
                </button>
              )}
            </label>
            <label className="repository-filter">
              <Icon name="repositories" />
              <select
                aria-label="Filter by repository"
                value={repo}
                onChange={(e) => setRepo(e.target.value)}
              >
                <option value="all">All repositories</option>
                {workspace.repositories.map(({ name: r }) => (
                  <option key={r}>{r}</option>
                ))}
              </select>
            </label>
          </div>
          <div
            id="review-results"
            role="tabpanel"
            aria-labelledby={`tab-${tab}`}
            tabIndex={0}
          >
            {infrastructureStarted !== null && (
              <InfrastructureStartup started={infrastructureStarted} />
            )}
            <div
              className="table-scroll"
              hidden={infrastructureStarted !== null && !visible.length}
            >
              {/* Explicit roles keep table semantics in Safari, which drops
                  them when the narrow card layout changes table display. */}
              <table role="table">
                <thead role="rowgroup">
                  <tr role="row">
                    <th role="columnheader">Pull request</th>
                    <th role="columnheader">Agents</th>
                    <th role="columnheader">Status</th>
                    <th role="columnheader" className="findings-heading">
                      Findings
                    </th>
                    <th role="columnheader">Started</th>
                    <th role="columnheader">
                      <span className="sr-only">Open review</span>
                    </th>
                  </tr>
                </thead>
                <tbody role="rowgroup">
                  {visible.map((r) => (
                    <tr key={r.id} role="row">
                      <td role="cell">
                        <button
                          className="review-title"
                          onClick={() => onOpen(r)}
                        >
                          {r.title}
                        </button>
                        <div className="review-meta">
                          <span>{r.repo}</span>
                          <span>#{r.number}</span>
                          <span>by {r.author}</span>
                        </div>
                      </td>
                      <td role="cell">
                        <ProviderStack names={r.agents} />
                      </td>
                      <td role="cell">
                        <Status state={r.state} />
                      </td>
                      <td role="cell" className="findings-cell">
                        {r.findings === null ? (
                          <span className="muted">—</span>
                        ) : r.findings === 0 ? (
                          <span className="zero-findings">
                            <Icon name="check" />0
                          </span>
                        ) : (
                          r.findings
                        )}
                      </td>
                      <td role="cell" className="time-cell">
                        {r.time}
                      </td>
                      <td role="cell">
                        <button
                          className="icon-button row-open"
                          aria-label={`Open review for ${r.title}`}
                          onClick={() => onOpen(r)}
                        >
                          <Icon name="chevron" />
                        </button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {!visible.length && infrastructureStarted === null && (
              <div className="empty-state">
                <Icon name="search" />
                <h3>
                  {loading
                    ? "Loading reviews…"
                    : failed
                      ? "Review results unavailable"
                      : unfiltered
                        ? period === "all"
                          ? "No reviews yet"
                          : "No reviews in the last 7 days"
                        : "No matching reviews"}
                </h3>
                <p>
                  {loading
                    ? "Fetching current review state…"
                    : failed
                      ? "Retry loading reviews below."
                      : unfiltered
                        ? period === "all"
                          ? "Review a pull request to start your first review."
                          : "Review a pull request to start one, or show all time to see earlier reviews."
                        : "Start a pull-request review or change your filters."}
                </p>
                {/* Filters only explain a resolved empty result. */}
                {loading || failed ? null : unfiltered ? (
                  period !== "all" && (
                    <button
                      className="button button-secondary"
                      onClick={() => {
                        setPeriod("all");
                        // This button disappears; keep focus on the period
                        // it changed.
                        periodRef.current?.focus();
                      }}
                    >
                      Show all time
                    </button>
                  )
                ) : (
                  <button
                    className="button button-secondary"
                    onClick={() => {
                      onFilters({
                        tab: "all",
                        search: "",
                        repo: "all",
                        period: "7",
                      });
                      // This button disappears; keep focus on the first
                      // filter it cleared.
                      searchRef.current?.focus();
                    }}
                  >
                    Clear filters
                  </button>
                )}
              </div>
            )}
            <div
              className="table-footer"
              hidden={infrastructureStarted !== null && !visible.length}
            >
              <span role="status">
                {countUnknown
                  ? "Review count unavailable"
                  : `${visible.length} ${visible.length === 1 ? "review" : "reviews"}${failed ? " shown (incomplete)" : ""}`}
              </span>
              <span>Times shown in your local timezone</span>
            </div>
          </div>
        </div>
      </section>
      <div className="workflow-note">
        <Icon name="branch" />
        <p>
          Open or update a pull request in a connected repository to trigger its
          saved review behavior.
          <br />
          <a href="#review-settings">
            Configure reviewers and review processing <span>→</span>
          </a>
        </p>
      </div>
    </>
  );
}

function ReviewDetail({
  review,
  onClose,
}: {
  review: Review;
  onClose: () => void;
}) {
  const [data, setData] = useState<ReviewDetailData | null>(null);
  const [error, setError] = useState("");
  const [tab, setTab] = useState("overview");
  const [retry, setRetry] = useState(0);
  const [infrastructureStarted, setInfrastructureStarted] = useState<
    number | null
  >(null);
  useEffect(() => {
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    setInfrastructureStarted(null);
    // A running review keeps polling through transient failures until a
    // successful read shows that it has finished.
    let running = review.state === "running" || review.state === "queued";
    const load = async () => {
      try {
        const result = await requestReviewHistory<ReviewDetailData>(
          "/api/workspace/reviews/" +
            encodeURIComponent(review.id) +
            (review.execution
              ? "?execution=" + encodeURIComponent(review.execution)
              : ""),
          controller.signal,
          () => {
            const started = performance.now();
            if (controller.signal.aborted) return;
            // Startup progress is the current state; an earlier error is stale.
            setError("");
            setInfrastructureStarted((previous) => previous ?? started);
          },
        );
        setData(result);
        setError("");
        setInfrastructureStarted(null);
        running =
          result.review.state === "running" || result.review.state === "queued";
      } catch (error) {
        if (controller.signal.aborted) return;
        setInfrastructureStarted(null);
        setError(message(error));
      }
      if (running && !controller.signal.aborted)
        timer = setTimeout(() => void load(), 15000);
    };
    void load();
    return () => {
      controller.abort();
      if (timer) clearTimeout(timer);
    };
  }, [review.id, review.execution, retry]);
  const current = data ? presentReview(data.review) : review;
  return (
    <Modal title="Review details" wide onClose={onClose}>
      <div className="detail-heading">
        <div className="detail-repo">
          <Icon name="repositories" />
          {current.repo}
          <span>#{current.number}</span>
        </div>
        <h2>{current.title}</h2>
        <div className="detail-meta">
          <Status state={current.state} />
          <span>{current.time}</span>
        </div>
        <div className="commit-line">
          <Icon name="branch" />
          <span>{current.branch}</span>
          {current.commit ? (
            <code>{current.commit.slice(0, 7)}</code>
          ) : (
            <span className="muted">Commit not available yet</span>
          )}
        </div>
      </div>
      <div className="detail-tabs">
        {["overview", "findings"].map((value) => (
          <button
            key={value}
            aria-pressed={tab === value}
            onClick={() => setTab(value)}
          >
            {value === "overview" ? "Overview" : "Findings"}
          </button>
        ))}
      </div>
      <div className="detail-body">
        {infrastructureStarted !== null && (
          <InfrastructureStartup started={infrastructureStarted} />
        )}
        {error && (
          <div className="workspace-error" role="alert">
            <p>
              {error}
              {data && " The details below are from the last successful check."}
            </p>
            <button
              type="button"
              className="button button-secondary"
              onClick={() => {
                setError("");
                setRetry((value) => value + 1);
              }}
            >
              Retry loading review
            </button>
          </div>
        )}
        {!data ? (
          !error &&
          infrastructureStarted === null && <p role="status">Loading review…</p>
        ) : (
          <>
            {data.message && (
              <div className="notice notice-warning">
                <Icon name="alert" />
                <p>{data.message}</p>
              </div>
            )}
            {tab === "overview" ? (
              <>
                <section className="detail-section">
                  <h3>Independent reviewers</h3>
                  <div className="agent-progress">
                    {data.agents.map((agent) => (
                      <div key={agent.id}>
                        <ProviderMark name={agent.provider} />
                        <strong>{agent.label}</strong>
                        <span className="agent-model">
                          {agent.model} · {agent.reasoning}
                        </span>
                        <span className="agent-outcome">{agent.state}</span>
                        <span className="agent-time">{agent.duration}</span>
                        {agent.message && <p>{agent.message}</p>}
                      </div>
                    ))}
                  </div>
                </section>
                <dl className="run-facts">
                  <div>
                    <dt>Configuration</dt>
                    <dd>{current.configuration}</dd>
                  </div>
                  <div>
                    <dt>Duration</dt>
                    <dd>{current.duration}</dd>
                  </div>
                  <div>
                    <dt>Run</dt>
                    <dd>
                      <code>{current.id}</code>
                    </dd>
                  </div>
                </dl>
              </>
            ) : data.findings.length ? (
              data.findings.map((finding) => (
                <article className="finding-card" key={finding.id}>
                  <div className="finding-heading">
                    {finding.priority && (
                      <span className="priority">{finding.priority}</span>
                    )}
                    <h3>{finding.title}</h3>
                  </div>
                  {finding.file && (
                    <code>
                      {finding.file}:{finding.line}
                    </code>
                  )}
                  <p className="finding-body">{finding.body}</p>
                  {finding.sources.length > 0 && (
                    <details>
                      <summary>
                        <ProviderStack
                          names={finding.sources.map((s) => s.provider)}
                        />
                        <span>
                          {finding.sources.length} independent{" "}
                          {finding.sources.length === 1 ? "source" : "sources"}
                        </span>
                        <Icon name="chevron" />
                      </summary>
                      {finding.sources.map((source, i) => (
                        <div className="source-excerpt" key={i}>
                          <strong>{source.label}</strong>
                          <p>{source.body}</p>
                        </div>
                      ))}
                    </details>
                  )}
                </article>
              ))
            ) : (
              <div className="empty-state">
                <h3>
                  {current.state === "complete"
                    ? "No findings reported"
                    : "Findings are not available yet"}
                </h3>
                <p>
                  See the review status in GitHub for publication and recovery
                  information.
                </p>
              </div>
            )}
          </>
        )}
      </div>
      <footer className="detail-footer">
        <span>
          <img src="/assets/github.svg" alt="" />
          GitHub hosts publication and recovery actions.
        </span>
        <a
          href={current.githubURL}
          target="_blank"
          rel="noopener noreferrer"
          className="button button-secondary"
        >
          View in GitHub
          <Icon name="external" />
        </a>
      </footer>
    </Modal>
  );
}
function PullRequestPicker({
  onClose,
  onStarted,
  onSkip,
}: {
  onClose: () => void;
  onStarted: (review: ReviewSummary) => void;
  onSkip?: () => void;
}) {
  const workspace = useWorkspace();
  const [repository, setRepository] = useState(
    workspace.repositories[0]?.name || "",
  );
  const [pulls, setPulls] = useState<PullRequest[]>([]);
  const [selected, setSelected] = useState<number | null>(null);
  const [loading, setLoading] = useState(false);
  const [starting, setStarting] = useState(false);
  const [accepted, setAccepted] = useState("");
  const startRequest = useRef<{ key: string; id: string } | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    if (!repository) return;
    const controller = new AbortController();
    setLoading(true);
    setSelected(null);
    setAccepted("");
    setPulls([]);
    setError("");
    request<{ pulls: PullRequest[] }>(
      "/api/workspace/pulls?repository=" + encodeURIComponent(repository),
      undefined,
      controller.signal,
    )
      .then((data) => setPulls(data.pulls))
      .catch((e) => {
        if (!controller.signal.aborted) setError(message(e));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [repository]);
  return (
    <Modal title="Review a pull request" onClose={onClose}>
      <div className="standard-modal-content">
        <h2>Choose a pull request</h2>
        <p className="muted">
          Starting uses this repository’s saved reviewers and settings. Showing
          up to 100 recently updated open pull requests.
        </p>
        {onSkip && (
          <p className="muted">
            Your setup is saved. This first review is optional; you can start
            one from the dashboard whenever you’re ready.
          </p>
        )}
        <ChoiceMenu
          label="Repository"
          values={[repository]}
          options={workspace.repositories.map((r) => ({
            value: r.name,
            label: r.name,
          }))}
          onChange={([value]) => setRepository(value)}
        />
        {error && (
          <p role="alert" className="workspace-error">
            {error}
          </p>
        )}
        {loading ? (
          <p role="status">Loading open pull requests…</p>
        ) : (
          <fieldset className="pr-options">
            <legend>Open pull requests</legend>
            {pulls.map((pr) => (
              <label key={pr.number}>
                <input
                  type="radio"
                  name="pull-request"
                  checked={selected === pr.number}
                  onChange={() => {
                    setSelected(pr.number);
                    setAccepted("");
                  }}
                />
                <span>
                  <strong>{pr.title}</strong>
                  <small>
                    {pr.repo} #{pr.number} · {pr.author}
                  </small>
                </span>
              </label>
            ))}
            {!pulls.length && <p>No open pull requests in this repository.</p>}
          </fieldset>
        )}
        {accepted && <p role="status">{accepted}</p>}
        <div className="modal-actions">
          <button
            className="button button-secondary"
            disabled={starting}
            onClick={onSkip || onClose}
          >
            {onSkip ? "Skip for now" : "Cancel"}
          </button>
          <button
            className="button button-primary"
            disabled={!selected || starting || Boolean(accepted)}
            onClick={async () => {
              if (!selected) return;
              const key = repository + "#" + selected;
              if (startRequest.current?.key !== key)
                startRequest.current = { key, id: crypto.randomUUID() };
              setStarting(true);
              setError("");
              try {
                const result = await request<
                  ReviewSummary | { queued: true; message: string }
                >("/api/workspace/reviews/start", {
                  csrf: workspace.csrf,
                  repository,
                  pull: String(selected),
                  request: startRequest.current.id,
                });
                if ("queued" in result) {
                  setAccepted(result.message);
                } else {
                  onStarted(result);
                }
              } catch (e) {
                setError(message(e));
              } finally {
                setStarting(false);
              }
            }}
          >
            {starting ? "Starting…" : "Start review"}
            <Icon name="arrow" />
          </button>
        </div>
      </div>
    </Modal>
  );
}
function CopyApproval({ value, label }: { value: string; label: string }) {
  const [status, setStatus] = useState("");
  return (
    <span className="approval-copy">
      <button
        type="button"
        className="button button-secondary"
        aria-label={`Copy ${label}`}
        onClick={async () => {
          try {
            await navigator.clipboard.writeText(value);
            setStatus(`${label === "code" ? "Code" : "Link"} copied`);
          } catch {
            setStatus("Couldn’t copy. Select the text and copy it manually.");
          }
        }}
      >
        {status.endsWith("copied") ? "Copied" : `Copy ${label}`}
      </button>
      <span role="status">{status}</span>
    </span>
  );
}

function shouldPollConnection(flow: ConnectionFlow) {
  return flow.Refresh && !flow.Response;
}

function ConnectionPoll({
  provider,
  onStatus,
  onError,
}: {
  provider: string;
  onStatus: (value: ConnectionFlow) => void;
  onError: (error: string) => void;
}) {
  const report = useEffectEvent(onStatus);
  const fail = useEffectEvent(onError);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const poll = async () => {
      try {
        const value = await request<ConnectionFlow>(
          "/api/workspace/connections/" + provider,
          undefined,
          signal,
        );
        if (signal.aborted) return;
        report(value);
        if (shouldPollConnection(value)) timer = setTimeout(poll, 1500);
      } catch (error) {
        if (!signal.aborted) fail(message(error));
      }
    };
    let timer = setTimeout(poll, 1500);
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [provider]);
  return null;
}

function ConnectionProgress({
  phase,
  initialElapsed,
}: {
  initialElapsed: number;
  phase: "starting" | "approval" | "complete" | "connected";
}) {
  const [started] = useState(() => performance.now() - initialElapsed * 1000);
  const [now, setNow] = useState(() => performance.now());
  useEffect(() => {
    if (phase === "approval" || phase === "connected") return;
    const timer = setInterval(() => setNow(performance.now()), 1000);
    return () => clearInterval(timer);
  }, [phase]);
  const elapsed = (now - started) / 1000;
  const progress =
    phase === "connected"
      ? 1
      : phase === "approval"
        ? 0.5
        : phase === "complete"
          ? 0.5 + estimatedProgress(elapsed, 60) * 0.5
          : estimatedProgress(elapsed, 60) * 0.5;
  const status =
    phase === "approval"
      ? "Waiting for your approval. Take your time; return here when you’re done."
      : phase === "connected"
        ? "Connection confirmed."
        : elapsed < 60
          ? "Estimated wait: about a minute. This updates automatically."
          : "Taking a little longer. We’re still checking automatically.";
  return (
    <div className="connection-progress">
      <div
        className="infrastructure-startup-bar"
        role="progressbar"
        aria-label="Agent sign-in progress"
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(progress * 100)}
        aria-valuetext={status}
      >
        <span style={{ width: `${progress * 100}%` }} />
      </div>
      <p role="status">{status}</p>
    </div>
  );
}

function ConnectionPanel({
  flow,
  busy,
  onRespond,
}: {
  flow: ConnectionFlow;
  busy: boolean;
  onRespond: (response: string) => Promise<void>;
}) {
  const [response, setResponse] = useState("");
  const phase = flow.Connected
    ? "connected"
    : flow.URL || flow.Code || flow.Response
      ? "approval"
      : flow.State === "Completing sign-in"
        ? "complete"
        : flow.State.startsWith("Starting ") && flow.Refresh
          ? "starting"
          : null;
  return (
    <section className="connection-panel" aria-live="polite">
      <h2>{flow.State}</h2>
      <p>{flow.Message}</p>
      {phase && (
        <ConnectionProgress
          key={phase}
          phase={phase}
          initialElapsed={flow.ElapsedSeconds}
        />
      )}
      {flow.Code && (
        <div className="approval-row">
          <code className="approval-code">{flow.Code}</code>
          <CopyApproval key={flow.Code} value={flow.Code} label="code" />
        </div>
      )}
      {flow.URL && (
        <div className="approval-link">
          <div className="approval-row">
            <a
              href={flow.URL}
              target="_blank"
              rel="noopener noreferrer"
              className="button button-primary"
            >
              Open {flow.Name} approval page
              <Icon name="external" />
            </a>
            <CopyApproval key={flow.URL} value={flow.URL} label="link" />
          </div>
          <span className="approval-url">{flow.URL}</span>
        </div>
      )}
      {flow.Response && (
        <form
          onSubmit={async (event) => {
            event.preventDefault();
            if (busy) return;
            try {
              await onRespond(response);
              setResponse("");
            } catch {
              /* The parent retains the actionable error and current response. */
            }
          }}
        >
          <label>
            Authorization code from {flow.Name}
            <input
              type="password"
              required
              maxLength={2048}
              autoComplete="off"
              value={response}
              onChange={(event) => setResponse(event.target.value)}
            />
          </label>
          <button
            type="submit"
            disabled={busy}
            className="button button-primary"
          >
            Complete connection
          </button>
        </form>
      )}
      {flow.Refresh && !flow.Response && !phase && (
        <p role="status">Checking connection progress automatically…</p>
      )}
    </section>
  );
}

type AccountConnectionFlow = {
  State: string;
  Message: string;
  URL: string;
  Poll: boolean;
  Use: string;
  Status: string;
  RetryAfter: number;
};
function AccountConnectionCard({
  onRefresh,
}: {
  onRefresh: () => Promise<Workspace>;
}) {
  const workspace = useWorkspace();
  const owner = workspace.user.id === workspace.owner.id;
  const [open, setOpen] = useState(false);
  const [flow, setFlow] = useState<AccountConnectionFlow | null>(null);
  const [label, setLabel] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const acting = useRef(false);
  const load = async (start = false) => {
    if (acting.current) return;
    acting.current = true;
    setPending(true);
    setError("");
    try {
      const next = await request<AccountConnectionFlow>(
        "/api/workspace/account",
        start ? { csrf: workspace.csrf, action: "connect", label } : undefined,
      );
      setFlow(next);
      if (next.State === "Connected") await onRefresh();
    } catch (e) {
      setError(message(e));
      setFlow((current) => (current ? { ...current, Poll: false } : current));
    } finally {
      acting.current = false;
      setPending(false);
    }
  };
  useEffect(() => {
    if (!open || !flow?.Poll || pending) return;
    const timer = setTimeout(
      () => void load(),
      Math.max(2, flow.RetryAfter || 0) * 1000,
    );
    return () => clearTimeout(timer);
  }, [open, flow, pending]);
  return (
    <>
      {!workspace.accountLinked && (
        <section
          className="account-connection-card"
          aria-label="MAR account connection"
        >
          <div>
            <strong>MAR account</strong>
            <p>
              {workspace.accountLinked
                ? "This installation is connected to your MAR account."
                : "Link this installation to your MAR account before starting reviews. Connecting starts no review, purchase, or trial."}
            </p>
            {!owner && !workspace.accountLinked && (
              <p>
                Ask @{workspace.owner.login}, the installation owner, to connect
                this account.
              </p>
            )}
          </div>
          {workspace.accountLinked ? (
            <Status state="healthy">Connected</Status>
          ) : (
            owner && (
              <button
                type="button"
                className="button button-secondary"
                onClick={() => {
                  setOpen(true);
                  void load();
                }}
              >
                Connect MAR account <Icon name="arrow" />
              </button>
            )
          )}
        </section>
      )}
      {open && (
        <Modal title="Connect your MAR account" onClose={() => setOpen(false)}>
          <div className="standard-modal-content account-connection-content">
            <h2>{flow?.State || "Checking your account connection…"}</h2>
            {flow && <p>{flow.Message}</p>}
            {error && (
              <p className="workspace-error" role="alert">
                {error}
              </p>
            )}
            {flow?.URL && (
              <a
                className="button button-primary"
                href={flow.URL}
                target="_blank"
                rel="noopener noreferrer"
              >
                Open MAR approval page <Icon name="external" />
              </a>
            )}
            {flow?.URL && (
              <p>
                Approve in the new tab, then return here. This window checks the
                connection automatically.
              </p>
            )}
            {!pending &&
              flow &&
              !flow.Poll &&
              flow.State !== "Connected" &&
              !flow.URL && (
                <>
                  <label>
                    Installation label (optional)
                    <input
                      value={label}
                      maxLength={80}
                      autoComplete="off"
                      onChange={(event) => setLabel(event.target.value)}
                    />
                  </label>
                  <button
                    type="button"
                    className="button button-primary"
                    onClick={() => void load(true)}
                  >
                    Connect MAR account
                  </button>
                </>
              )}
            {pending && <p role="status">Checking connection…</p>}
            {flow?.Poll && !pending && (
              <p role="status">Waiting for your approval…</p>
            )}
            {flow?.State === "Connected" ? (
              <button
                type="button"
                className="button button-primary"
                onClick={() => setOpen(false)}
              >
                Done
              </button>
            ) : (
              <button
                type="button"
                className="text-button"
                disabled={pending}
                onClick={() => void load()}
              >
                Refresh account status
              </button>
            )}
          </div>
        </Modal>
      )}
    </>
  );
}

function InstallationPage({
  readiness,
}: {
  readiness: { ready: boolean; message: string };
}) {
  const workspace = useWorkspace();
  const readinessDetail = readiness.message.trim();
  return (
    <div className="installation-page">
      <div className="page-heading">
        <div>
          <div className="heading-eyebrow">YOUR SELF-HOSTED WORKSPACE</div>
          <h1>Installation</h1>
          <p>Your MAR. Running in your AWS account.</p>
        </div>
      </div>
      <section
        className="installation-overview"
        aria-labelledby="installation-name"
      >
        <div className="installation-overview-heading">
          <span className="installation-cloud">
            <Icon name="cloud" />
          </span>
          <div>
            <h2 id="installation-name">{workspaceName(workspace)}</h2>
            <p>Customer-owned infrastructure</p>
          </div>
          <Status state={workspace.installed ? "healthy" : "interrupted"}>
            {workspace.installed ? "Running" : "Installation in progress"}
          </Status>
        </div>
        {workspace.update && (
          <section className="installation-update" aria-label="MAR update">
            <h3>Update MAR</h3>
            <p>
              Installed {workspace.update.installed || "Status unavailable"} ·
              Available {workspace.update.available || "No qualified update"}
            </p>
            <p>{workspace.update.pending} waiting review requests</p>
            {workspace.update.blocker && (
              <p role="status">{workspace.update.blocker}</p>
            )}
            {workspace.update.url && (
              <a
                className="button button-secondary"
                href={workspace.update.url}
              >
                {workspace.update.action || "View update status"}
              </a>
            )}
            <p>
              Update controls and recovery stay available on the independent
              update page.
            </p>
          </section>
        )}
        <p className="installation-ownership">
          This workspace runs in infrastructure you own. Repository access and
          provider credentials are managed in your AWS account.
        </p>
        <dl className="installation-facts">
          <div>
            <dt>AWS account</dt>
            <dd>
              <code>{workspace.identity.Account || "Account unavailable"}</code>
            </dd>
          </div>
          <div>
            <dt>AWS region</dt>
            <dd>{workspace.identity.Region || "Region unavailable"}</dd>
          </div>
          <div>
            <dt>GitHub account under review</dt>
            <dd>{workspace.githubReviewAccount}</dd>
          </div>
          <div>
            <dt>Administrator</dt>
            <dd>@{workspace.owner.login}</dd>
          </div>
          <div>
            <dt>MAR account</dt>
            <dd>
              <Status
                state={workspace.accountLinked ? "healthy" : "interrupted"}
              >
                {workspace.accountLinked ? "Connected" : "Needs attention"}
              </Status>
            </dd>
          </div>
        </dl>
      </section>
      <section
        className="installation-readiness"
        aria-labelledby="installation-readiness-title"
      >
        <h2 id="installation-readiness-title">
          Installation and review readiness
        </h2>
        <div className="installation-state-row">
          <span className="check-disc">
            <Icon name="check" />
          </span>
          <div>
            <h3>
              {workspace.installed
                ? "Installation complete"
                : "Installation not confirmed complete"}
            </h3>
            <p>
              {workspace.installationMessage}{" "}
              {!workspace.installed && (
                <a href="/setup">View installation progress →</a>
              )}
            </p>
          </div>
        </div>
        <div
          className={`installation-state-row ${readiness.ready ? "" : "needs-attention"}`}
        >
          <span
            className={`check-disc ${readiness.ready ? "" : "check-disc-warning"}`}
          >
            <Icon name={readiness.ready ? "check" : "alert"} />
          </span>
          <div>
            <h3>
              {readiness.ready
                ? "Ready for reviews"
                : "Review setup needs attention"}
            </h3>
            <p>
              {readinessDetail &&
                (/[.!?]$/.test(readinessDetail)
                  ? readinessDetail
                  : readinessDetail + ".") + " "}
              Provider usage limits are separate.
            </p>
            <div className="installation-state-links">
              <a href="#connections">
                Review connections
                <Icon name="arrow" />
              </a>
              <a href="#review-settings">
                Review settings
                <Icon name="arrow" />
              </a>
            </div>
          </div>
        </div>
      </section>
      <section className="installation-readiness">
        <h2>Access and MAR account</h2>
        <p>{workspace.accountMessage}</p>
        {workspace.user.id === workspace.owner.id && (
          <a className="text-button" href="/license">
            Manage MAR account connection <Icon name="arrow" />
          </a>
        )}
        <h3>Administrators</h3>
        <p>@{workspace.owner.login} · Owner</p>
        {workspace.administrators.map((user) => (
          <div key={user.id} className="administrator-row">
            <span>@{user.login}</span>
            <form method="post" action="/access/remove">
              <input type="hidden" name="csrf" value={workspace.csrf} />
              <input type="hidden" name="id" value={user.id} />
              <button className="text-button">Remove access</button>
            </form>
          </div>
        ))}
        <form method="post" action="/access/preview">
          <input type="hidden" name="csrf" value={workspace.csrf} />
          <label>
            GitHub username
            <input name="username" maxLength={39} required autoComplete="off" />
          </label>
          <button className="button button-secondary">
            Look up administrator
          </button>
        </form>
      </section>
    </div>
  );
}

type ChoiceOption = {
  value: string;
  label: string;
  description?: string;
  provider?: string;
  disabled?: boolean;
};
function ChoiceMenu({
  label,
  values,
  options,
  onChange,
  disabled = false,
  multiple = false,
  triggerLabel,
  actionLabel,
  onAction,
}: {
  label: string;
  values: string[];
  options: ChoiceOption[];
  onChange: (values: string[]) => void;
  disabled?: boolean;
  multiple?: boolean;
  triggerLabel?: string;
  actionLabel?: string;
  onAction?: () => void;
}) {
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const action = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(0);
  const [position, setPosition] = useState({
    top: 0,
    left: 0,
    width: 220,
    maxHeight: 320,
  });
  const typeahead = useRef({ text: "", time: 0 });
  const selectedIndex = () => {
    const selected = options.findIndex(
      (o) => values.includes(o.value) && !o.disabled,
    );
    return selected >= 0
      ? selected
      : Math.max(
          0,
          options.findIndex((o) => !o.disabled),
        );
  };
  const close = () => {
    menu.current?.hidePopover();
    trigger.current?.focus({ preventScroll: true });
  };
  const placement = () => {
    const rect = trigger.current!.getBoundingClientRect();
    const width = Math.min(Math.max(rect.width, 220), innerWidth - 24);
    const height = Math.min(
      320,
      options.reduce(
        (height, option) => height + (option.description ? 50 : 35),
        12,
      ) + (multiple ? 54 : 0),
      innerHeight - 24,
    );
    const top =
      innerHeight - rect.bottom - 8 >= height
        ? rect.bottom + 6
        : Math.max(12, rect.top - height - 6);
    return {
      top,
      left: Math.max(12, Math.min(rect.left, innerWidth - width - 12)),
      width,
      maxHeight: height,
    };
  };
  const show = () => {
    if (disabled) return;
    setPosition(placement());
    setActive(selectedIndex());
    menu.current!.showPopover();
    setOpen(true);
  };
  useEffect(() => {
    if (open)
      menu.current
        ?.querySelector(`[data-option-index="${active}"]`)
        ?.scrollIntoView({ block: "nearest" });
  }, [active, open]);
  useEffect(() => {
    if (!open) return;
    const hide = (event: Event) => {
      if (event.target instanceof Node && menu.current?.contains(event.target))
        return;
      const rect = trigger.current?.getBoundingClientRect();
      if (
        !rect ||
        rect.bottom < 0 ||
        rect.top > innerHeight ||
        rect.right < 0 ||
        rect.left > innerWidth
      )
        menu.current?.hidePopover();
      else setPosition(placement());
    };
    window.addEventListener("scroll", hide, true);
    window.addEventListener("resize", hide);
    return () => {
      window.removeEventListener("scroll", hide, true);
      window.removeEventListener("resize", hide);
    };
  }, [open]);
  const choose = (index: number) => {
    const option = options[index];
    if (!option || option.disabled) return;
    onChange(
      multiple
        ? values.includes(option.value)
          ? values.filter((v) => v !== option.value)
          : [...values, option.value]
        : [option.value],
    );
    if (!multiple) close();
  };
  const move = (delta: number) => {
    let next = active;
    for (let i = 0; i < options.length; i++) {
      next = (next + delta + options.length) % options.length;
      if (!options[next].disabled) {
        setActive(next);
        return;
      }
    }
  };
  return (
    <>
      <button
        ref={trigger}
        type="button"
        className={`choice-trigger ${multiple ? "choice-multiple" : ""}`}
        role="combobox"
        aria-label={label}
        aria-expanded={open}
        aria-haspopup="listbox"
        aria-controls={id}
        aria-activedescendant={open ? `${id}-${active}` : undefined}
        disabled={disabled}
        onClick={() => (open ? close() : show())}
        onKeyDown={(event) => {
          if (event.key === "ArrowDown" || event.key === "ArrowUp") {
            event.preventDefault();
            if (!open) show();
            else move(event.key === "ArrowDown" ? 1 : -1);
          } else if (event.key === "Home" && open) {
            event.preventDefault();
            setActive(options.findIndex((o) => !o.disabled));
          } else if (event.key === "End" && open) {
            event.preventDefault();
            setActive(options.findLastIndex((o) => !o.disabled));
          } else if (event.key === "Enter" || event.key === " ") {
            event.preventDefault();
            if (open) choose(active);
            else show();
          } else if (event.key === "Escape" && open) {
            event.preventDefault();
            close();
          } else if (event.key === "Tab" && open) {
            if (multiple && !event.shiftKey && values.length && onAction) {
              event.preventDefault();
              action.current?.focus();
            } else menu.current?.hidePopover();
          } else if (
            event.key.length === 1 &&
            !event.ctrlKey &&
            !event.metaKey
          ) {
            const now = Date.now();
            typeahead.current = {
              text:
                (now - typeahead.current.time < 700
                  ? typeahead.current.text
                  : "") + event.key.toLowerCase(),
              time: now,
            };
            const index = options.findIndex(
              (o) =>
                !o.disabled &&
                o.label.toLowerCase().startsWith(typeahead.current.text),
            );
            if (!open) show();
            if (index >= 0) setActive(index);
          }
        }}
      >
        <span>
          {triggerLabel ||
            (multiple
              ? `${values.length} selected`
              : options.find((o) => o.value === values[0])?.label ||
                values[0] ||
                "Choose…")}
        </span>
        <Icon name={multiple ? "plus" : "chevron"} />
      </button>
      {createPortal(
        <div
          ref={menu}
          className="choice-popover"
          popover="auto"
          style={position}
          onToggle={(event) =>
            setOpen((event.nativeEvent as ToggleEvent).newState === "open")
          }
        >
          <div
            id={id}
            role="listbox"
            aria-label={label}
            aria-multiselectable={multiple || undefined}
            className="choice-list"
          >
            {options.map((option, index) => (
              <button
                key={option.value}
                id={`${id}-${index}`}
                data-option-index={index}
                type="button"
                role="option"
                tabIndex={-1}
                aria-selected={values.includes(option.value)}
                disabled={option.disabled}
                className={`choice-option ${index === active ? "choice-active" : ""}`}
                onMouseDown={(event) => event.preventDefault()}
                onMouseEnter={() => setActive(index)}
                onClick={() => choose(index)}
              >
                {multiple ? (
                  <span
                    className={`choice-checkbox ${values.includes(option.value) ? "checked" : ""}`}
                  >
                    {values.includes(option.value) && <Icon name="check" />}
                  </span>
                ) : (
                  <span className="choice-check">
                    {values.includes(option.value) && <Icon name="check" />}
                  </span>
                )}
                {option.provider && (
                  <span aria-hidden="true">
                    <ProviderMark name={option.provider} />
                  </span>
                )}
                <span className="choice-copy">
                  <strong>{option.label}</strong>
                  {option.description && <small>{option.description}</small>}
                </span>
              </button>
            ))}
          </div>
          {multiple && (
            <div className="choice-footer">
              <span>{values.length} selected</span>
              <button
                ref={action}
                type="button"
                className="button button-primary"
                disabled={!values.length || !onAction}
                onKeyDown={(event) => {
                  if (event.key === "Escape") {
                    event.preventDefault();
                    close();
                  } else if (event.key === "Tab") {
                    if (event.shiftKey) {
                      event.preventDefault();
                      trigger.current?.focus();
                    } else close();
                  }
                }}
                onClick={() => {
                  onAction?.();
                  close();
                }}
              >
                {actionLabel || "Add selected reviewers"}
              </button>
            </div>
          )}
        </div>,
        trigger.current?.closest("dialog") || document.body,
      )}
    </>
  );
}
function useProviderOptions(provider: string) {
  const choices = useWorkspace().models[provider];
  if (!choices) throw new Error("Model choices unavailable for " + provider);
  return choices;
}
function effortLabel(value: string) {
  return (
    (
      {
        xhigh: "Extra high",
        max: "Max",
        ultra: "Ultra",
        none: "None",
        minimal: "Minimal",
        low: "Low",
        medium: "Medium",
        high: "High",
      } as Record<string, string>
    )[value] || value
  );
}
function fixedEffort(provider: string, model: string, stage = false) {
  return provider === "Antigravity" && (stage || model.startsWith("gemini-"))
    ? model.match(/-(low|medium|high|xhigh)$/)?.[1]
    : undefined;
}
function selectModel(
  selection: StageConfig,
  model: string,
  stage = false,
): StageConfig {
  return {
    ...selection,
    model,
    reasoning:
      fixedEffort(selection.provider, model, stage) || selection.reasoning,
  };
}
function ModelChoice({
  label,
  selection,
  onChange,
  disabled = false,
  stage = false,
}: {
  label: string;
  selection: StageConfig;
  onChange: (selection: StageConfig) => void;
  disabled?: boolean;
  stage?: boolean;
}) {
  const [custom, setCustom] = useState(false);
  const allModels: string[] = useProviderOptions(selection.provider).models;
  const models =
    stage && selection.provider === "Antigravity"
      ? allModels.filter(
          (model) => !!fixedEffort(selection.provider, model, true),
        )
      : allModels;
  const options: ChoiceOption[] = models.map((model) => ({
    value: model,
    label: model,
  }));
  if (selection.model && !models.includes(selection.model))
    options.unshift({
      value: selection.model,
      label: selection.model,
      description: "Saved model",
    });
  options.push({
    value: "__custom__",
    label: "Custom model ID…",
    description: "Use an available model from your provider account",
  });
  if (custom)
    return (
      <div className="custom-model-editor">
        <input
          aria-label={`${label} custom ID`}
          autoFocus
          disabled={disabled}
          maxLength={256}
          value={selection.model}
          onChange={(event) =>
            onChange(selectModel(selection, event.target.value, stage))
          }
        />
        <button
          type="button"
          className="text-button"
          disabled={disabled}
          onClick={() => setCustom(false)}
          aria-label={`Return to ${label} list`}
        >
          List
        </button>
      </div>
    );
  return (
    <ChoiceMenu
      label={label}
      values={[selection.model]}
      triggerLabel={selection.model ? undefined : "Choose a model"}
      options={options}
      disabled={disabled}
      onChange={([model]) =>
        model === "__custom__"
          ? setCustom(true)
          : onChange(selectModel(selection, model, stage))
      }
    />
  );
}
function ReasoningChoice({
  label,
  selection,
  onChange,
  disabled = false,
  stage = false,
}: {
  label: string;
  selection: StageConfig;
  onChange: (selection: StageConfig) => void;
  disabled?: boolean;
  stage?: boolean;
}) {
  const fixed = fixedEffort(selection.provider, selection.model, stage);
  const efforts: string[] = useProviderOptions(selection.provider).efforts;
  return (
    <ChoiceMenu
      label={label}
      values={[fixed || selection.reasoning]}
      options={efforts.map((value) => ({ value, label: effortLabel(value) }))}
      disabled={disabled || !!fixed}
      triggerLabel={
        fixed
          ? `${effortLabel(fixed)} · fixed`
          : !selection.reasoning
            ? "Choose reasoning"
            : undefined
      }
      onChange={([reasoning]) => onChange({ ...selection, reasoning })}
    />
  );
}
function ConnectionPill({
  provider,
  connected,
}: {
  provider: string;
  connected: boolean;
}) {
  return (
    <a
      href="#connections"
      className={`connection-pill ${connected ? "" : "missing"}`}
      aria-label={`${provider} ${connected ? "account connected" : "connection required before this reviewer can run"}`}
    >
      <Icon name={connected ? "check" : "alert"} />
      {connected ? "Connected" : "Connect account"}
    </a>
  );
}

type ReviewerConfig = {
  id: string;
  label: string;
  provider: string;
  model: string;
  reasoning: string;
  enabled: boolean;
  intensity?: string;
};
type StageConfig = { provider: string; model: string; reasoning: string };
type ReviewConfig = {
  reviewers: ReviewerConfig[];
  normalize: StageConfig;
  combine: StageConfig;
  followups: number;
};
type ConfigOverrides = Partial<ReviewConfig>;
type ConfigBlock = keyof ReviewConfig;
function requiredConnections(config: ReviewConfig) {
  return config.reviewers.some((r) => r.enabled)
    ? Array.from(
        new Set([
          ...config.reviewers.filter((r) => r.enabled).map((r) => r.provider),
          config.normalize.provider,
          config.combine.provider,
        ]),
      )
    : [];
}
const configBlockTitles: Record<ConfigBlock, string> = {
  reviewers: "Independent reviewers",
  normalize: "Normalize the findings",
  combine: "Consolidate the findings",
  followups: "Automatic follow-up reviews",
};
function ModelCatalogControls() {
  const workspace = useWorkspace();
  const actions = useContext(WorkspaceActionsContext);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [statusOpen, setStatusOpen] = useState(false);
  if (!workspace.catalog || !actions) return null;
  const refreshing = workspace.catalog.some((provider) => provider.refreshing);
  return (
    <>
      <div className="catalog-controls">
        <div className="catalog-description">
          <strong>Native model choices</strong>
          <p>
            {refreshing
              ? "Refreshing model choices…"
              : "Choices refresh automatically each day. Custom model IDs are also supported."}
          </p>
        </div>
        <div className="catalog-actions">
          <button
            type="button"
            className="text-button catalog-status-button"
            onClick={() => setStatusOpen(true)}
          >
            Model status
          </button>
          <button
            type="button"
            className="button button-secondary"
            disabled={pending}
            onClick={async () => {
              setPending(true);
              setError("");
              try {
                await (refreshing
                  ? actions.checkModels()
                  : actions.refreshModels());
              } catch {
                setError(
                  "Model refresh could not be confirmed. Existing choices are retained. Open Model status, then retry the same refresh.",
                );
              } finally {
                setPending(false);
              }
            }}
          >
            {pending
              ? "Loading…"
              : refreshing
                ? "Check refresh status"
                : "Refresh models"}
          </button>
        </div>
        {error && (
          <p className="workspace-error" role="alert">
            {error}
          </p>
        )}
      </div>
      {statusOpen && (
        <Modal title="Model status" onClose={() => setStatusOpen(false)}>
          <div className="standard-modal-content model-status-content">
            <p>Current model choices from your connected providers.</p>
            <div className="model-status-list">
              {workspace.catalog.map((provider) => (
                <div key={provider.provider}>
                  <strong>{provider.provider}</strong>
                  <p>{provider.message}</p>
                </div>
              ))}
            </div>
          </div>
        </Modal>
      )}
    </>
  );
}
function ConfigurationEditor({
  defaults,
  saved,
  repository,
  blocks,
  onSave,
  connections,
  revision,
}: {
  revision: number;
  connections: Record<string, boolean>;
  defaults: ReviewConfig;
  saved: ConfigOverrides;
  repository?: string;
  blocks: ConfigBlock[];
  onSave: (config: ConfigOverrides, revision: number) => Promise<number>;
}) {
  const workspace = useWorkspace();
  const providerConfigs = Object.fromEntries(
    workspace.providerDefaults.reviewers.map((r) => [
      r.provider,
      { model: r.model, reasoning: r.reasoning },
    ]),
  );
  const baseRevision = useRef(revision);
  const [submitting, setSubmitting] = useState(false);
  const [saveError, setSaveError] = useState("");
  const [draft, setDraft] = useState<ConfigOverrides>(() =>
    structuredClone(saved),
  );
  const [baseline, setBaseline] = useState<ConfigOverrides>(() =>
    structuredClone(saved),
  );
  const [savedNotice, setSavedNotice] = useState(false);
  const [addProviders, setAddProviders] = useState<string[]>([]);
  const dirty = blocks.some(
    (block) => JSON.stringify(draft[block]) !== JSON.stringify(baseline[block]),
  );
  useEffect(() => {
    if (!dirty && !submitting && revision !== baseRevision.current) {
      baseRevision.current = revision;
      setDraft(structuredClone(saved));
      setBaseline(structuredClone(saved));
      setSavedNotice(false);
    }
  }, [revision, saved, dirty, submitting]);
  const effective = { ...defaults, ...draft };
  const change = (patch: ConfigOverrides) => {
    setDraft((d) => ({ ...d, ...patch }));
    setSavedNotice(false);
  };
  const inherit = (block: ConfigBlock, enabled: boolean) => {
    setDraft((d) => {
      const next = { ...d };
      if (enabled) delete next[block];
      else Object.assign(next, { [block]: structuredClone(defaults[block]) });
      return next;
    });
    setSavedNotice(false);
  };
  const updateReviewer = (id: string, patch: Partial<ReviewerConfig>) =>
    change({
      reviewers: effective.reviewers.map((r) =>
        r.id === id ? { ...r, ...patch } : r,
      ),
    });
  return (
    <form
      className="configuration-editor"
      onSubmit={async (e) => {
        e.preventDefault();
        if (submitting) return;
        setSubmitting(true);
        setSaveError("");
        try {
          const savedRevision = await onSave(
            repository
              ? draft
              : Object.fromEntries(
                  blocks.filter((b) => b in draft).map((b) => [b, draft[b]]),
                ),
            baseRevision.current,
          );
          baseRevision.current = savedRevision;
          setBaseline(structuredClone(draft));
          setSavedNotice(true);
        } catch (error) {
          setSaveError(message(error));
        } finally {
          setSubmitting(false);
        }
      }}
    >
      <div className="editor-scroll">
        <ModelCatalogControls />
        {saveError && (
          <div className="workspace-error" role="alert">
            {saveError}
            <button
              type="button"
              className="text-button"
              onClick={() => location.reload()}
            >
              Reload saved settings
            </button>
          </div>
        )}
        {blocks.map((block) => {
          const inherited = !!repository && !(block in draft);
          return (
            <section className="editor-block" data-block={block} key={block}>
              <div className="editor-section-heading">
                <div>
                  <h3>{configBlockTitles[block]}</h3>
                  {block === "reviewers" && (
                    <p>
                      Run enabled reviewers independently. Manage account access
                      in <a href="#connections">Connections</a>.
                    </p>
                  )}
                  {block === "normalize" && (
                    <p>
                      Turn native reviews into structured findings, retaining
                      their original sources.
                    </p>
                  )}
                  {block === "combine" && (
                    <p>
                      Group overlapping findings into one review for GitHub.
                    </p>
                  )}
                  {block === "followups" && (
                    <p>Limit automatic reviews after the first full review.</p>
                  )}
                </div>
                <div className="editor-statuses">
                  {(block === "normalize" || block === "combine") && (
                    <ConnectionPill
                      provider={effective[block].provider}
                      connected={connections[effective[block].provider]}
                    />
                  )}
                  {repository && (
                    <span
                      className={`inheritance-badge ${inherited ? "" : "custom"}`}
                    >
                      {inherited
                        ? "Installation defaults"
                        : "Repository override"}
                    </span>
                  )}
                </div>
              </div>
              {repository && (
                <label className="inheritance-toggle">
                  <input
                    type="checkbox"
                    checked={inherited}
                    onChange={(e) => inherit(block, e.target.checked)}
                  />
                  Use installation defaults for{" "}
                  {block === "reviewers"
                    ? "reviewers"
                    : block === "normalize"
                      ? "Normalize"
                      : block === "combine"
                        ? "Consolidate"
                        : "follow-ups"}
                </label>
              )}
              <fieldset disabled={inherited} className="editor-fields">
                <legend className="sr-only">{configBlockTitles[block]}</legend>
                {block === "reviewers" ? (
                  <div className="reviewer-edit-list">
                    <div className="reviewer-table-wrap">
                      {/* Explicit roles: see the review list table. */}
                      <table className="reviewer-table" role="table">
                        <thead role="rowgroup">
                          <tr role="row">
                            <th role="columnheader">
                              <span className="sr-only">Enabled</span>
                            </th>
                            <th role="columnheader">Reviewer name</th>
                            <th role="columnheader">Model</th>
                            <th role="columnheader">Reasoning</th>
                            <th role="columnheader">Review intensity</th>
                            <th role="columnheader">Account</th>
                            <th role="columnheader">
                              <span className="sr-only">Remove</span>
                            </th>
                          </tr>
                        </thead>
                        <tbody role="rowgroup">
                          {effective.reviewers.map((r) => (
                            <tr
                              key={r.id}
                              role="row"
                              className={r.enabled ? "" : "reviewer-disabled"}
                            >
                              <td role="cell">
                                <label className="reviewer-enabled">
                                  <input
                                    type="checkbox"
                                    aria-label={`Enable ${reviewerTitle(r, effective.reviewers)}`}
                                    checked={r.enabled}
                                    onChange={(e) =>
                                      updateReviewer(r.id, {
                                        enabled: e.target.checked,
                                      })
                                    }
                                  />
                                  <span>Enable</span>
                                </label>
                              </td>
                              <td role="cell">
                                <div className="reviewer-name-cell">
                                  <ProviderMark name={r.provider} />
                                  <div>
                                    <input
                                      value={r.label}
                                      required
                                      maxLength={100}
                                      aria-label={`${reviewerTitle(r, effective.reviewers)} reviewer name`}
                                      onChange={(e) =>
                                        updateReviewer(r.id, {
                                          label: e.target.value,
                                        })
                                      }
                                    />
                                    {reviewerTitle(r, effective.reviewers) !==
                                      r.provider && <span>{r.provider}</span>}
                                  </div>
                                </div>
                              </td>
                              <td role="cell">
                                <ModelChoice
                                  label={`${reviewerTitle(r, effective.reviewers)} model`}
                                  selection={r}
                                  disabled={inherited}
                                  onChange={(selection) =>
                                    updateReviewer(r.id, selection)
                                  }
                                />
                              </td>
                              <td role="cell">
                                <ReasoningChoice
                                  label={`${reviewerTitle(r, effective.reviewers)} reasoning`}
                                  selection={r}
                                  disabled={inherited}
                                  onChange={(selection) =>
                                    updateReviewer(r.id, selection)
                                  }
                                />
                              </td>
                              <td role="cell">
                                {r.provider === "Claude" ? (
                                  <ChoiceMenu
                                    label={`${reviewerTitle(r, effective.reviewers)} review intensity`}
                                    values={[r.intensity || "medium"]}
                                    disabled={inherited}
                                    options={["low", "medium", "high"].map(
                                      (value) => ({
                                        value,
                                        label: effortLabel(value),
                                      }),
                                    )}
                                    onChange={([intensity]) =>
                                      updateReviewer(r.id, { intensity })
                                    }
                                  />
                                ) : (
                                  <span
                                    className="not-applicable"
                                    aria-label="Not applicable"
                                  >
                                    —
                                  </span>
                                )}
                              </td>
                              <td role="cell">
                                <ConnectionPill
                                  provider={r.provider}
                                  connected={connections[r.provider]}
                                />
                              </td>
                              <td role="cell">
                                <button
                                  type="button"
                                  className="icon-button remove-reviewer"
                                  title="Remove reviewer; Save applies the change"
                                  aria-label={`Remove ${reviewerTitle(r, effective.reviewers)} reviewer`}
                                  onClick={() =>
                                    change({
                                      reviewers: effective.reviewers.filter(
                                        (item) => item.id !== r.id,
                                      ),
                                    })
                                  }
                                >
                                  <Icon name="close" />
                                </button>
                              </td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                    <div className="add-reviewer">
                      <ChoiceMenu
                        label="Add reviewers"
                        triggerLabel="Add reviewers"
                        multiple
                        values={addProviders}
                        disabled={inherited}
                        options={providerNames.map((name) => ({
                          value: name,
                          label: name,
                          provider: name,
                          disabled: !connections[name],
                          description: connections[name]
                            ? "Connected account"
                            : "Connect this account first",
                        }))}
                        onChange={setAddProviders}
                        actionLabel={`Add ${addProviders.length || ""} ${addProviders.length === 1 ? "reviewer" : "reviewers"}`}
                        onAction={
                          effective.reviewers.filter((r) => r.enabled).length +
                            addProviders.length >
                          10
                            ? undefined
                            : () => {
                                const labels = effective.reviewers.map(
                                  (r) => r.label,
                                );
                                const added = addProviders.map((provider) => {
                                  const label = uniqueLabel(provider, labels);
                                  labels.push(label);
                                  return {
                                    id:
                                      "reviewer_" +
                                      crypto.randomUUID().replaceAll("-", ""),
                                    label,
                                    provider,
                                    model: providerConfigs[provider].model,
                                    reasoning:
                                      providerConfigs[
                                        provider
                                      ].reasoning.toLowerCase(),
                                    enabled: true,
                                    ...(provider === "Claude"
                                      ? { intensity: "medium" }
                                      : {}),
                                  };
                                });
                                change({
                                  reviewers: [...effective.reviewers, ...added],
                                });
                                setAddProviders([]);
                              }
                        }
                      />
                      <span className="field-help">
                        {effective.reviewers.filter((r) => r.enabled).length +
                          addProviders.length >
                        10
                          ? "At most 10 reviewers can be enabled."
                          : "Each added reviewer has its own name and settings."}
                      </span>
                    </div>
                  </div>
                ) : block === "followups" ? (
                  <>
                    <label className="followup-field">
                      Maximum automatic follow-ups per pull request
                      <input
                        type="number"
                        min="0"
                        step="1"
                        required
                        value={
                          Number.isFinite(effective.followups)
                            ? effective.followups
                            : ""
                        }
                        onChange={(e) =>
                          change({
                            followups:
                              e.target.value === ""
                                ? NaN
                                : Number(e.target.value),
                          })
                        }
                      />
                    </label>
                    <p className="field-help">
                      {Number.isFinite(effective.followups)
                        ? effective.followups === 0
                          ? "The initial review runs automatically. Later reviews require an explicit request."
                          : `${effective.followups + 1} automatic reviews in total: the initial review and up to ${effective.followups} follow-ups.`
                        : "Enter a whole number of zero or more."}
                    </p>
                    <details className="behavior-explanation">
                      <summary>How follow-ups work</summary>
                      <p>
                        Later reviews cover changes since the shared review
                        checkpoint when that history is applicable. An admitted
                        attempt uses an allowance even if it fails. Explicit
                        review requests bypass this allowance without consuming
                        or resetting it. Running reviews keep their existing
                        settings.
                      </p>
                    </details>
                  </>
                ) : (
                  <div className="stage-table-wrap">
                    {/* Explicit roles: see the review list table. */}
                    <table className="stage-table" role="table">
                      <thead role="rowgroup">
                        <tr role="row">
                          <th role="columnheader">Agent</th>
                          <th role="columnheader">Model</th>
                          <th role="columnheader">Reasoning</th>
                        </tr>
                      </thead>
                      <tbody role="rowgroup">
                        <tr role="row">
                          <td role="cell">
                            <ChoiceMenu
                              label={`${configBlockTitles[block]} agent`}
                              values={[effective[block].provider]}
                              disabled={inherited}
                              options={providerNames.map((name) => ({
                                value: name,
                                label: name,
                                provider: name,
                                disabled: !connections[name],
                              }))}
                              onChange={([provider]) =>
                                change({
                                  [block]: {
                                    provider,
                                    model: providerConfigs[provider].model,
                                    reasoning:
                                      providerConfigs[
                                        provider
                                      ].reasoning.toLowerCase(),
                                  },
                                })
                              }
                            />
                          </td>
                          <td role="cell">
                            <ModelChoice
                              label={`${configBlockTitles[block]} model`}
                              selection={effective[block]}
                              stage
                              disabled={inherited}
                              onChange={(selection) =>
                                change({ [block]: selection })
                              }
                            />
                          </td>
                          <td role="cell">
                            <ReasoningChoice
                              label={`${configBlockTitles[block]} reasoning`}
                              selection={effective[block]}
                              stage
                              disabled={inherited}
                              onChange={(selection) =>
                                change({ [block]: selection })
                              }
                            />
                          </td>
                        </tr>
                      </tbody>
                    </table>
                  </div>
                )}
              </fieldset>
              {block === "reviewers" &&
                effective.reviewers.every((r) => !r.enabled) && (
                  <div className="inline-notice">
                    No reviewers are enabled. New reviews are paused for
                    repositories using this reviewer list.
                  </div>
                )}
            </section>
          );
        })}
      </div>
      <div className="editor-save-bar">
        <div>
          <strong role="status">
            {dirty
              ? "Unsaved changes"
              : savedNotice
                ? "Settings saved"
                : "No unsaved changes"}
          </strong>
          <span>
            Applies to new reviews; running reviews keep their settings.
          </span>
        </div>
        <div>
          <button
            type="button"
            className="button button-secondary"
            disabled={!dirty || submitting}
            onClick={() => {
              setDraft(structuredClone(saved));
              setBaseline(structuredClone(saved));
              baseRevision.current = revision;
              setSavedNotice(false);
            }}
          >
            Discard changes
          </button>
          <button
            className="button button-primary"
            type="submit"
            disabled={!dirty || submitting}
          >
            Save {repository ? "repository settings" : "defaults"}
          </button>
        </div>
      </div>
    </form>
  );
}
function RepositoryDetails({
  repository,
  defaults,
  saved,
  onSave,
  connections,
  revision,
}: {
  revision: number;
  connections: Record<string, boolean>;
  repository: string;
  defaults: ReviewConfig;
  saved: ConfigOverrides;
  onSave: (config: ConfigOverrides, revision: number) => Promise<number>;
}) {
  return (
    <div className="standard-modal-content repository-modal-content">
      <div className="repository-page-heading">
        <div>
          <h2>{repository}</h2>
          <p>
            Configure this repository. Each section inherits installation
            defaults until customized.
          </p>
        </div>
      </div>
      <ConfigurationEditor
        key={repository}
        repository={repository}
        defaults={defaults}
        saved={saved}
        connections={connections}
        blocks={["reviewers", "normalize", "combine", "followups"]}
        revision={revision}
        onSave={onSave}
      />
    </div>
  );
}

function SecondaryPage({
  view,
  onConnectionAction,
  connectionCheckedAt,
  defaults,
  onRepository,
  onRefreshRepositories,
  refreshingRepositories,
  onDefaultsSave,
  connections,
  readiness,
  revision,
  flow,
  onRespond,
  busy,
}: {
  revision: number;
  flow: ConnectionFlow | null;
  onRespond: (response: string) => Promise<void>;
  busy: string | null;
  readiness: { ready: boolean; message: string };
  connections: Record<string, boolean>;
  defaults: ReviewConfig;
  onRepository: (name: string) => void;
  onRefreshRepositories: () => void;
  refreshingRepositories: boolean;
  onDefaultsSave: (
    config: ConfigOverrides,
    revision: number,
  ) => Promise<number>;
  view: Exclude<DashboardView, "reviews">;
  onConnectionAction: (
    name: string,
    action: "connect" | "reconnect" | "disconnect" | "check" | "status",
  ) => void;
  connectionCheckedAt: Record<string, string>;
}) {
  const workspace = useWorkspace();
  if (view === "installation")
    return <InstallationPage readiness={readiness} />;
  const titles = {
    connections: [
      "Connections",
      "Connect the accounts your reviewers use. Credentials stay in your AWS account.",
    ],
    "review-settings": [
      "Review settings",
      "Choose your reviewers, models, and the agents that process their findings.",
    ],
    repositories: [
      "Repositories",
      "GitHub controls which repositories this workspace can access. After changing access in GitHub, return here and refresh the list.",
    ],
  };
  return (
    <>
      <div className="page-heading">
        <div>
          <div className="heading-eyebrow">WORKSPACE CONFIGURATION</div>
          <h1>{titles[view][0]}</h1>
          <p>{titles[view][1]}</p>
        </div>
        {view === "repositories" && workspace.githubSettingsURL && (
          <a
            className="button button-primary"
            href={workspace.githubSettingsURL}
            target="_blank"
            rel="noopener noreferrer"
          >
            Add or remove repositories in GitHub <Icon name="external" />
          </a>
        )}
      </div>
      {view === "connections" ? (
        <>
          <div className="section-heading">
            <h2>Account connections</h2>
            <span>
              {Object.values(connections).filter(Boolean).length} connected
            </span>
          </div>
          {flow && (
            <ConnectionPanel
              key={`${flow.Provider}/${flow.Attempt}`}
              busy={busy !== null}
              flow={flow}
              onRespond={onRespond}
            />
          )}
          <div className="connection-table-wrap">
            <table className="connection-table">
              <thead>
                <tr>
                  <th>Account</th>
                  <th>Status</th>
                  <th>Last checked</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {providerNames.map((n) => (
                  <tr key={n}>
                    <td>
                      <div className="connection-account">
                        <ProviderMark name={n} />
                        <div>
                          <strong>{n}</strong>
                          <span>
                            {connections[n]
                              ? "Subscription account"
                              : "Account access required"}
                          </span>
                        </div>
                      </div>
                    </td>
                    <td>
                      <Status
                        state={connections[n] ? "healthy" : "interrupted"}
                      >
                        {connections[n]
                          ? "Connected"
                          : workspace.connections.find((c) => c.provider === n)
                              ?.state || "Not connected"}
                      </Status>
                    </td>
                    <td className="connection-time">
                      {connectionCheckedAt[n] || "Not checked"}
                    </td>
                    <td>
                      <div className="connection-actions">
                        {connections[n] ? (
                          <>
                            <button
                              className="button button-secondary"
                              onClick={() => onConnectionAction(n, "check")}
                              disabled={busy !== null}
                              aria-label={`Check ${n} connection`}
                            >
                              Check status
                            </button>
                            <button
                              className="button button-secondary"
                              onClick={() => onConnectionAction(n, "reconnect")}
                              disabled={
                                busy !== null ||
                                !workspace.connections.find(
                                  (c) => c.provider === n,
                                )?.start
                              }
                              aria-label={`Reconnect ${n}`}
                            >
                              Reconnect
                            </button>
                            <button
                              className="text-button disconnect-action"
                              onClick={() =>
                                onConnectionAction(n, "disconnect")
                              }
                              disabled={
                                busy !== null ||
                                !workspace.connections.find(
                                  (c) => c.provider === n,
                                )?.disconnect
                              }
                              aria-label={`Disconnect ${n}`}
                            >
                              Disconnect
                            </button>
                          </>
                        ) : (
                          <>
                            {/* A pending removal offers only its retry. After a
                            failed sign-in, saved credentials may remain, so
                            removal is offered beside a new connection. */}
                            <button
                              className="button button-primary"
                              onClick={() =>
                                onConnectionAction(
                                  n,
                                  workspace.connections.find(
                                    (c) => c.provider === n,
                                  )?.start
                                    ? "connect"
                                    : workspace.connections.find(
                                          (c) => c.provider === n,
                                        )?.disconnect
                                      ? "disconnect"
                                      : "check",
                                )
                              }
                              disabled={busy !== null}
                              aria-label={`Connect ${n}`}
                            >
                              {workspace.connections.find(
                                (c) => c.provider === n,
                              )?.start
                                ? "Connect account"
                                : workspace.connections.find(
                                      (c) => c.provider === n,
                                    )?.disconnect
                                  ? "Retry disconnect"
                                  : "View status"}
                              <Icon name="arrow" />
                            </button>
                            {workspace.connections.find((c) => c.provider === n)
                              ?.start &&
                              workspace.connections.find(
                                (c) => c.provider === n,
                              )?.disconnect && (
                                <button
                                  className="text-button disconnect-action"
                                  onClick={() =>
                                    onConnectionAction(n, "disconnect")
                                  }
                                  disabled={busy !== null}
                                  aria-label={`Disconnect ${n}`}
                                >
                                  Disconnect
                                </button>
                              )}
                          </>
                        )}
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <div className="workflow-note">
            <Icon name="shield" />
            <p>
              Status checks confirm the saved sign-in receipt. Run a
              pull-request review to confirm model access and available usage.
              <br />
              Your credentials stay in your AWS account.
            </p>
          </div>
        </>
      ) : view === "review-settings" ? (
        <>
          <div className="config-scope-bar">
            <h2>Installation defaults</h2>
            <a href="#repositories">
              Repository overrides <Icon name="arrow" />
            </a>
          </div>
          <ConfigurationEditor
            key="workspace-reviewers"
            defaults={defaults}
            saved={defaults}
            blocks={["reviewers", "normalize", "combine", "followups"]}
            connections={connections}
            revision={revision}
            onSave={onDefaultsSave}
          />
        </>
      ) : view === "repositories" ? (
        <>
          <div className="section-heading">
            <h2>Connected repositories</h2>
            <button
              className="text-button"
              disabled={refreshingRepositories}
              onClick={onRefreshRepositories}
            >
              Refresh repositories
            </button>
          </div>
          {!workspace.repositoriesError && !workspace.githubSettingsURL && (
            <p className="workspace-error" role="alert">
              MAR couldn’t find this workspace’s GitHub App installation
              settings. Refresh the page. If the link is still unavailable, ask
              the GitHub organization or account owner to open the installed
              App’s settings.
            </p>
          )}
          {!workspace.repositoriesError && workspace.repositoriesIncomplete && (
            <p className="workspace-error" role="status">
              {workspace.githubMessage}
            </p>
          )}
          {workspace.repositoriesError ? (
            <div className="workspace-error" role="alert">
              <p>
                MAR couldn’t load the repository list. {workspace.githubMessage}
              </p>
              {workspace.githubPermissionsURL && (
                <a
                  className="text-button"
                  href={workspace.githubPermissionsURL}
                  target="_blank"
                  rel="noopener noreferrer"
                >
                  Open GitHub App permissions <Icon name="external" />
                </a>
              )}
            </div>
          ) : workspace.repositories.length > 0 ? (
            <>
              <div className="settings-list">
                {workspace.repositories.map(({ id, name, overrides }) => (
                  <button
                    className="configuration-row repository-row"
                    key={id}
                    onClick={() => onRepository(name)}
                  >
                    <Icon name="repositories" />
                    <div className="configuration-name">
                      <strong>{name}</strong>
                      <span>Automatic reviews on pull request updates</span>
                    </div>
                    <span
                      className={`inheritance-badge ${Object.keys(overrides).length ? "custom" : ""}`}
                    >
                      {Object.keys(overrides).length
                        ? "Repository overrides"
                        : "Installation defaults"}
                    </span>
                    <span className="muted">
                      {
                        (overrides.reviewers || defaults.reviewers).filter(
                          (r) => r.enabled,
                        ).length
                      }{" "}
                      reviewers
                    </span>
                    <Icon name="chevron" />
                  </button>
                ))}
              </div>
              <div className="workflow-note">
                <Icon name="repositories" />
                <p>
                  Repositories inherit installation defaults until you customize
                  their review configuration.
                </p>
              </div>
            </>
          ) : (
            !workspace.repositoriesIncomplete && (
              <p className="muted">No repositories are connected.</p>
            )
          )}
        </>
      ) : null}
    </>
  );
}

const setupSteps = [
  ["workspace", "Your workspace", "Make yourself at home"],
  ["connections", "Connect providers", "Sign in to your review accounts"],
  ["settings", "Review settings", "Choose how MAR reviews"],
  ["repositories", "Repositories", "Confirm repository access"],
  ["ready", "Ready for reviews", "Start your first review"],
];
const approvedModels: Record<string, RegExp> = {
  Codex: /^gpt-\d+(?:\.\d+)*-sol$/,
  Claude: /^claude-opus-\d+(?:-\d+)*$/,
  Antigravity: /^gemini-\d+(?:\.\d+)*-hydrogen-high$/,
  Grok: /^grok-\d+(?:\.\d+)*$/,
  Muse: /^muse-wonder-\d+(?:\.\d+)*$/,
};
const versionOrder = new Intl.Collator("en", { numeric: true });

function recommendation(
  provider: string,
  workspace: Workspace,
  normalize = false,
): StageConfig {
  const { models, efforts } = workspace.models[provider];
  const haiku = normalize && provider === "Claude";
  const alias = haiku ? "haiku" : "opus";
  const family = haiku
    ? /^claude-haiku-\d+(?:-\d+)*$/
    : approvedModels[provider];
  const model =
    provider === "Claude" && models.includes(alias)
      ? alias
      : models
          .filter((id) => family.test(id))
          .sort(versionOrder.compare)
          .at(-1);
  const preferred = provider === "Codex" ? "medium" : "high";
  const reasoning =
    (model && fixedEffort(provider, model)) ||
    (efforts.includes(preferred) ? preferred : "");
  return { provider, model: (reasoning && model) || "", reasoning };
}

const preferredStage = { normalize: "Claude", combine: "Codex" };

function recommendedStage(
  key: "normalize" | "combine",
  workspace: Workspace,
  connected: string[],
) {
  const preferred = preferredStage[key];
  const providers = connected.includes(preferred)
    ? [preferred, ...connected.filter((provider) => provider !== preferred)]
    : connected;
  const choices = providers.map((provider) =>
    recommendation(provider, workspace, key === "normalize"),
  );
  return choices.find((choice) => choice.model) ?? choices[0] ?? null;
}
function workspaceReadiness(workspace: Workspace) {
  return {
    ready: workspace.ready,
    message: !workspace.installed
      ? workspace.installationMessage
      : workspace.providerMessage ||
        (!workspace.accountLinked
          ? workspace.accountMessage
          : workspace.githubMessage),
  };
}
function setupDraft(workspace: Workspace, connected: string[]): ReviewConfig {
  const config = workspace.defaults;
  if (workspace.revision > 0 || !connected.length) return config;
  return {
    ...config,
    reviewers: config.reviewers.map((r) => ({
      ...r,
      ...(connected.includes(r.provider) &&
        recommendation(r.provider, workspace)),
      enabled: connected.includes(r.provider),
    })),
    normalize: recommendedStage("normalize", workspace, connected)!,
    combine: recommendedStage("combine", workspace, connected)!,
  };
}
function SetupWalkthrough({
  onSave,
  onRefresh,
  onConnectionAction,
  onRepository,
  onFinish,
  onReview,
  readiness,
  busy,
}: {
  onSave: (config: ConfigOverrides, revision: number) => Promise<number>;
  onRefresh: () => Promise<Workspace>;
  onConnectionAction: (
    name: string,
    action: "connect" | "check" | "status",
  ) => void;
  onRepository: (name: string) => void;
  onFinish: () => void;
  onReview: () => void;
  readiness: { ready: boolean; message: string };
  busy: string | null;
}) {
  const workspace = useWorkspace(),
    steps = setupSteps;
  const githubSettingsURL =
    workspace.githubPermissionsURL ?? workspace.githubSettingsURL;
  const connected = workspace.connections
    .filter((c) => c.connected)
    .map((c) => c.provider);
  const [step, setStep] = useState(() =>
    Math.max(
      0,
      steps.findIndex(([key]) => key === location.hash.split("/")[1]),
    ),
  );
  // Follow refreshed catalogs until the first edit, then keep the draft
  // and its source revision together until the save succeeds.
  const [edited, setEdited] = useState<{
    config: ReviewConfig;
    revision: number;
  } | null>(null);
  const config =
    edited?.config ??
    (step === 2 ? setupDraft(workspace, connected) : workspace.defaults);
  const setConfig = (change: (draft: ReviewConfig) => ReviewConfig) =>
    setEdited((previous) => ({
      config: change(previous?.config ?? config),
      revision: previous?.revision ?? workspace.revision,
    }));
  const [pending, setPending] = useState(false),
    [error, setError] = useState("");
  const saving = useRef(false);
  const connection = (name: string) =>
    workspace.connections.find((c) => c.provider === name);
  const selected = config.reviewers.filter((r) => r.enabled);
  const incomplete = [...selected, config.normalize, config.combine].some(
    (r) => !r.model || !r.reasoning,
  );
  const settingsReady =
    !incomplete &&
    selected.length > 0 &&
    selected.length <= 10 &&
    requiredConnections(config).every((p) => connected.includes(p));
  const ready = workspace.ready;
  const repositories = workspace.repositories.map((r) => r.name);
  const overrides = Object.fromEntries(
    workspace.repositories.map((r) => [r.name, r.overrides]),
  );
  const go = (next: number) => {
    setError("");
    setStep(next);
    history.replaceState(null, "", "#setup/" + steps[next][0]);
    window.scrollTo(0, 0);
    requestAnimationFrame(() => document.getElementById("step-title")?.focus());
  };
  useEffect(() => {
    document.title = "Set up your reviews · MAR workspace";
    const syncStep = () => {
      setStep(
        Math.max(
          0,
          steps.findIndex(([key]) => key === location.hash.split("/")[1]),
        ),
      );
      setError("");
      window.scrollTo(0, 0);
    };
    window.addEventListener("hashchange", syncStep);
    return () => window.removeEventListener("hashchange", syncStep);
  }, []);
  const update = (id: string, patch: Partial<ReviewerConfig>) =>
    setConfig((c) => ({
      ...c,
      reviewers: c.reviewers.map((r) => (r.id === id ? { ...r, ...patch } : r)),
    }));
  const addReviewer = (provider: string) =>
    setConfig((c) => ({
      ...c,
      reviewers: [
        ...c.reviewers,
        {
          ...workspace.providerDefaults.reviewers.find(
            (r) => r.provider === provider,
          )!,
          ...recommendation(provider, workspace),
          id: "reviewer_" + crypto.randomUUID().replaceAll("-", ""),
          label: uniqueLabel(
            provider,
            c.reviewers.map((r) => r.label),
          ),
          enabled: true,
        },
      ],
    }));
  const useConnectedReviewers = () =>
    setConfig((c) => ({
      ...c,
      reviewers: c.reviewers.map((r) => ({
        ...r,
        enabled: connected.includes(r.provider),
      })),
    }));
  const persist = async () => {
    if (JSON.stringify(config) !== JSON.stringify(workspace.defaults)) {
      if (incomplete)
        throw new Error(
          "Choose a model and reasoning for each enabled reviewer and stage.",
        );
      // Keep disabled roster entries even if no recommendation was available.
      const reviewers = config.reviewers.flatMap((r) => {
        if (r.enabled || (r.model && r.reasoning)) return [r];
        const original = workspace.defaults.reviewers.find(
          (saved) => saved.id === r.id,
        );
        return original ? [{ ...original, enabled: false }] : [];
      });
      await onSave(
        { ...config, reviewers },
        edited?.revision ?? workspace.revision,
      );
    } else await onRefresh();
    setEdited(null);
  };
  const act = async (action: () => Promise<void>) => {
    if (saving.current) return;
    saving.current = true;
    setPending(true);
    setError("");
    try {
      await action();
    } catch (e) {
      setError(message(e));
    } finally {
      saving.current = false;
      setPending(false);
    }
  };
  const refreshStatus = () =>
    act(async () => {
      await onRefresh();
    });
  const finishLater = () =>
    act(async () => {
      if (incomplete) {
        if (
          edited &&
          !window.confirm(
            "Discard your unsaved setup changes and finish later?",
          )
        )
          return;
      } else await persist();
      onFinish();
    });
  const continueSetup = () =>
    act(async () => {
      if (step === 2) await persist();
      if (step === 3) await onRefresh();
      if (step === 4) {
        const fresh = await onRefresh();
        if (!fresh.ready)
          throw new Error(
            workspaceReadiness(fresh).message ||
              "Review setup needs attention. Check your current connections and repository settings.",
          );
        onReview();
      } else go(step + 1);
    });
  const canContinue =
    step === 1
      ? connected.length > 0 && workspace.accountLinked
      : step === 2
        ? settingsReady
        : true;
  const disconnected = requiredConnections(config).filter(
    (p) => !connected.includes(p),
  );
  // Why the primary action is disabled, named from the requirement that
  // failed; shown at every width beside the button.
  const blocker =
    step === 1 && !workspace.accountLinked
      ? "Connect your MAR account to continue."
      : step === 1 && !canContinue
        ? "Connect at least one provider to continue."
        : step === 2 && !canContinue
          ? selected.length === 0
            ? "Enable at least one connected reviewer to continue."
            : selected.length > 10
              ? "Enable at most 10 reviewers to continue."
              : incomplete
                ? "Choose a model and reasoning for each enabled reviewer and stage."
                : "Connect " +
                  disconnected.join(", ") +
                  " or choose connected agents to continue."
          : step === 4 && !ready
            ? "Finish the setup above to choose a pull request."
            : "";
  if (!workspace.installed)
    return (
      <div className="walkthrough">
        <InstallationPage readiness={readiness} />
        <WorkspaceFooter />
      </div>
    );
  return (
    <div className="walkthrough">
      <header className="wizard-header">
        <a
          className="brand"
          href="#setup/workspace"
          onClick={(e) => {
            e.preventDefault();
            go(0);
          }}
        >
          <img src="/assets/logo.svg" alt="" />
          <span>
            multi-agent
            <br />
            reviewer<span className="brand-label">WORKSPACE</span>
          </span>
        </a>
        <div className="wizard-identity">
          <Icon name="cloud" />
          <span>
            {workspace.identity.Account} <i>·</i> {workspace.identity.Region}
          </span>
        </div>
        <button
          className="text-button"
          disabled={pending}
          onClick={() => void finishLater()}
        >
          Finish later <Icon name="chevron" />
        </button>
      </header>
      <div className="wizard-layout">
        <nav className="step-rail" aria-label="Review setup steps">
          <div className="rail-caption">SET UP YOUR REVIEWS</div>
          <ol>
            {steps.map(([key, title, desc], i) => (
              <li
                key={key}
                className={i === step ? "current" : i < step ? "complete" : ""}
              >
                <button
                  disabled={pending || i > step}
                  aria-current={i === step ? "step" : undefined}
                  onClick={() => go(i)}
                >
                  <span className="step-number">
                    {i < step ? <Icon name="check" /> : i + 1}
                  </span>
                  <span>
                    <strong>{title}</strong>
                    <small>{desc}</small>
                  </span>
                </button>
              </li>
            ))}
          </ol>
          <div className="rail-installed">
            <span className="check-disc">
              <Icon name="check" />
            </span>
            <div>
              <strong>Installation complete</strong>
              <p>MAR is running in your AWS account.</p>
            </div>
          </div>
        </nav>
        <main className="wizard-panel" id={"step-" + (step + 1)}>
          <div className="panel-content" inert={pending}>
            {error && (
              <div className="workspace-error" role="alert">
                {error}{" "}
                <button
                  className="text-button"
                  onClick={() => location.reload()}
                >
                  Reload saved settings
                </button>
              </div>
            )}
            <div className="step-eyebrow">
              STEP {step + 1} OF 5 <span>{steps[step][1]}</span>
            </div>
            {step === 0 && (
              <>
                <div className="welcome-cloud">
                  <Icon name="cloud" />
                </div>
                <h1 id="step-title" tabIndex={-1}>
                  Your MAR.
                  <br />
                  Running in your AWS account.
                </h1>
                <p className="step-intro">
                  Your installation is complete. Let's connect your providers
                  and configure your first review.
                </p>
                <div className="arrival-facts">
                  <div>
                    <span>AWS account</span>
                    <strong>
                      {workspace.identity.Account || "Unavailable"}
                    </strong>
                  </div>
                  <div>
                    <span>Region</span>
                    <strong>
                      {workspace.identity.Region || "Unavailable"}
                    </strong>
                  </div>
                  <div>
                    <span>GitHub account under review</span>
                    <strong>{workspace.githubReviewAccount}</strong>
                  </div>
                  <div>
                    <span>Administrator</span>
                    <strong>
                      @
                      {workspace.identity.Administrator ||
                        workspace.owner.login}
                    </strong>
                  </div>
                </div>
                <div className="arrival-status">
                  <div>
                    <span className="check-disc">
                      <Icon name="check" />
                    </span>
                    <div>
                      <strong>Installation complete</strong>
                      <p>Your infrastructure is deployed and running.</p>
                    </div>
                    <Status state="healthy">Running</Status>
                  </div>
                  <div>
                    <span className="setup-disc">
                      <Icon name="agents" />
                    </span>
                    <div>
                      <strong>Review setup</strong>
                      <p>
                        Connect accounts, choose reviewers, and confirm
                        repositories.
                      </p>
                    </div>
                    <span className="setup-label">Up next</span>
                  </div>
                </div>
              </>
            )}
            {step === 1 && (
              <>
                <h1 id="step-title" tabIndex={-1}>
                  Connect your review providers
                </h1>
                <p className="step-intro">
                  Sign in with the accounts you want MAR to use. Start with one
                  or connect several. You'll choose your reviewers next.
                </p>
                <AccountConnectionCard onRefresh={onRefresh} />
                <div className="provider-list">
                  {providerNames.map((name) => (
                    <div
                      className={
                        "provider-row " +
                        (connected.includes(name) ? "is-connected" : "")
                      }
                      key={name}
                    >
                      <ProviderMark name={name} />
                      <div className="provider-copy">
                        <strong>{name}</strong>
                        <span>
                          {connected.includes(name)
                            ? "Account connected"
                            : {
                                Codex: "Use your ChatGPT account",
                                Claude: "Use your Claude account",
                                Antigravity: "Use your Google account",
                                Grok: "Use your Grok account",
                                Muse: "Use your Muse account",
                              }[name]}
                        </span>
                      </div>
                      {connected.includes(name) ? (
                        <>
                          <Status state="healthy">Connected</Status>
                          <button
                            className="text-button"
                            disabled={pending || busy !== null}
                            onClick={() => onConnectionAction(name, "check")}
                          >
                            Check status
                          </button>
                        </>
                      ) : (
                        <button
                          className="button button-secondary"
                          disabled={
                            pending ||
                            busy !== null ||
                            (!connection(name)?.start &&
                              !connection(name)?.attempt)
                          }
                          onClick={() =>
                            onConnectionAction(
                              name,
                              connection(name)?.attempt &&
                                !connection(name)?.start
                                ? "status"
                                : "connect",
                            )
                          }
                        >
                          {busy === name
                            ? "Loading…"
                            : connection(name)?.attempt &&
                                !connection(name)?.start
                              ? "View connection"
                              : "Connect"}{" "}
                          <Icon name="external" />
                        </button>
                      )}
                    </div>
                  ))}
                </div>
                <p className="field-note">
                  <Icon name="shield" /> Credentials are stored in your AWS
                  account. You can add more providers later in Connections.
                </p>
              </>
            )}
            {step === 2 && (
              <>
                <h1 id="step-title" tabIndex={-1}>
                  Choose your reviewers
                </h1>
                <p className="step-intro">
                  Each enabled reviewer independently examines a pull request.
                  These defaults apply to your repositories unless you customize
                  them.
                </p>
                <div className="reviewer-cards">
                  {config.reviewers
                    .filter((r) => connected.includes(r.provider) || r.enabled)
                    .map((r) => {
                      const name = r.provider;
                      return (
                        <section
                          className={
                            "reviewer-card " +
                            (!r.enabled ? "reviewer-off" : "")
                          }
                          key={r.id}
                        >
                          <div className="reviewer-card-heading">
                            <ProviderMark name={name} />
                            <strong>
                              {reviewerTitle(r, config.reviewers)}
                            </strong>
                            <label className="enable-control">
                              <input
                                type="checkbox"
                                aria-label={
                                  "Enable " + reviewerTitle(r, config.reviewers)
                                }
                                checked={r.enabled}
                                disabled={
                                  pending ||
                                  (!connected.includes(name) && !r.enabled)
                                }
                                onChange={(e) =>
                                  update(r.id, { enabled: e.target.checked })
                                }
                              />{" "}
                              Enabled
                            </label>
                          </div>
                          <div className="reviewer-fields">
                            <label>
                              Model
                              <ModelChoice
                                label={
                                  reviewerTitle(r, config.reviewers) + " model"
                                }
                                selection={r}
                                disabled={
                                  pending ||
                                  !r.enabled ||
                                  !connected.includes(name)
                                }
                                onChange={(v) => update(r.id, v)}
                              />
                            </label>
                            <label>
                              Reasoning
                              <ReasoningChoice
                                label={
                                  reviewerTitle(r, config.reviewers) +
                                  " reasoning"
                                }
                                selection={r}
                                disabled={
                                  pending ||
                                  !r.enabled ||
                                  !connected.includes(name)
                                }
                                onChange={(v) => update(r.id, v)}
                              />
                            </label>
                          </div>
                          {connected.includes(name) &&
                            r.enabled &&
                            (!r.model || !r.reasoning) &&
                            !recommendation(name, workspace).model && (
                              <p className="field-note">
                                Recommendation unavailable for {name}. Refresh
                                models or choose a model and reasoning manually.
                              </p>
                            )}
                          {!connected.includes(name) && (
                            <p className="field-note">
                              Connect {name} to use this reviewer, or disable
                              it.
                            </p>
                          )}
                          {name === "Claude" && (
                            <label className="reviewer-intensity">
                              Review intensity
                              <ChoiceMenu
                                label={
                                  reviewerTitle(r, config.reviewers) +
                                  " review intensity"
                                }
                                values={[r.intensity || "medium"]}
                                options={["low", "medium", "high"].map(
                                  (value) => ({
                                    value,
                                    label: effortLabel(value),
                                  }),
                                )}
                                disabled={
                                  pending ||
                                  !r.enabled ||
                                  !connected.includes(name)
                                }
                                onChange={([intensity]) =>
                                  update(r.id, { intensity })
                                }
                              />
                            </label>
                          )}
                        </section>
                      );
                    })}
                </div>
                <div className="setup-reviewer-actions">
                  <ChoiceMenu
                    label="Add connected reviewer"
                    values={[]}
                    triggerLabel="Add reviewer"
                    disabled={pending || selected.length >= 10}
                    options={connected.map((name) => ({
                      value: name,
                      label: name,
                      provider: name,
                    }))}
                    onChange={([name]) => addReviewer(name)}
                  />
                  <button
                    className="text-button"
                    disabled={pending || !connected.length}
                    onClick={useConnectedReviewers}
                  >
                    Use connected reviewers
                  </button>
                </div>
                <ModelCatalogControls />
                <p className="inline-help">
                  Need another provider?{" "}
                  <button className="text-button" onClick={() => go(1)}>
                    Go back to connections
                  </button>
                </p>
                <section
                  className="stage-agent-settings"
                  aria-labelledby="stage-agent-title"
                >
                  <h2 id="stage-agent-title">
                    Turn reviews into one clear result
                  </h2>
                  <p>
                    After your reviewers finish, two agents prepare their
                    findings for GitHub. Choose from the providers you connected
                    in the previous step.
                  </p>
                  <div className="stage-agent-cards">
                    {(["normalize", "combine"] as const).map((key) => {
                      const title =
                          key === "normalize"
                            ? "Normalize the findings"
                            : "Consolidate the findings",
                        suggestion = recommendedStage(
                          key,
                          workspace,
                          connected,
                        ),
                        isRecommended =
                          suggestion &&
                          (["provider", "model", "reasoning"] as const).every(
                            (field) => config[key][field] === suggestion[field],
                          );
                      return (
                        <section
                          className="stage-agent-card"
                          key={key}
                          aria-label={title}
                        >
                          <div className="stage-agent-card-heading">
                            <span className="stage-agent-number">
                              {key === "normalize" ? "1" : "2"}
                            </span>
                            <h3>{title}</h3>
                          </div>
                          <p>
                            {key === "normalize"
                              ? "Normalize turns each reviewer's output into structured findings, keeping the original source attached."
                              : "Consolidate groups overlapping findings from all reviewers into one review for GitHub, keeping distinct issues separate."}
                          </p>
                          <div className="stage-agent-fields">
                            <label>
                              Agent
                              <ChoiceMenu
                                label={title + " agent"}
                                disabled={pending}
                                values={[config[key].provider]}
                                options={connected.map((n) => ({
                                  value: n,
                                  label: n,
                                  provider: n,
                                }))}
                                onChange={([provider]) =>
                                  setConfig((c) => ({
                                    ...c,
                                    [key]: recommendation(
                                      provider,
                                      workspace,
                                      key === "normalize",
                                    ),
                                  }))
                                }
                              />
                            </label>
                            <label>
                              Model
                              <ModelChoice
                                label={title + " model"}
                                selection={config[key]}
                                stage
                                disabled={pending}
                                onChange={(v) =>
                                  setConfig((c) => ({ ...c, [key]: v }))
                                }
                              />
                            </label>
                            <label>
                              Reasoning
                              <ReasoningChoice
                                label={title + " reasoning"}
                                selection={config[key]}
                                stage
                                disabled={pending}
                                onChange={(v) =>
                                  setConfig((c) => ({ ...c, [key]: v }))
                                }
                              />
                            </label>
                          </div>
                          {suggestion?.model ? (
                            <div className="stage-recommendation">
                              <div>
                                <strong>Recommended starting point</strong>
                                <p>
                                  {suggestion.provider} · {suggestion.model} ·{" "}
                                  {effortLabel(suggestion.reasoning)} reasoning
                                </p>
                                <span>
                                  {suggestion.provider !==
                                    preferredStage[key] &&
                                  connected.includes(preferredStage[key])
                                    ? `${preferredStage[key]} recommendation unavailable. Showing another connected agent.`
                                    : "You can choose a different agent above."}
                                </span>
                              </div>
                              <button
                                className="text-button"
                                disabled={
                                  pending ||
                                  !!isRecommended ||
                                  !connected.includes(suggestion.provider)
                                }
                                onClick={() =>
                                  setConfig((c) => ({
                                    ...c,
                                    [key]: { ...suggestion },
                                  }))
                                }
                              >
                                {isRecommended ? (
                                  <>
                                    <Icon name="check" /> Selected
                                  </>
                                ) : (
                                  "Use recommended"
                                )}
                              </button>
                            </div>
                          ) : (
                            <p className="field-note">
                              {suggestion
                                ? "Recommendation unavailable. Refresh models or choose a model and reasoning manually."
                                : "Connect an agent to get a recommendation."}
                            </p>
                          )}
                        </section>
                      );
                    })}
                  </div>
                </section>
                <section className="behavior-section">
                  <div>
                    <h2>Automatic follow-up reviews</h2>
                    <p>
                      After the first full review, run up to this many
                      additional reviews when new commits are pushed.
                    </p>
                  </div>
                  <ChoiceMenu
                    disabled={pending}
                    label="Automatic follow-up limit"
                    values={[String(config.followups)]}
                    options={Array.from(
                      new Set([0, 1, 2, 3, 4, 5, config.followups]),
                    )
                      .sort((a, b) => a - b)
                      .map((n) => ({
                        value: String(n),
                        label:
                          n === 0
                            ? "No automatic follow-ups"
                            : n + " follow-up" + (n === 1 ? "" : "s"),
                      }))}
                    onChange={([n]) =>
                      setConfig((c) => ({ ...c, followups: Number(n) }))
                    }
                  />
                </section>
              </>
            )}
            {step === 3 && (
              <>
                <h1 id="step-title" tabIndex={-1}>
                  Confirm your repositories
                </h1>
                <p className="step-intro">
                  Your GitHub App already has access to these repositories.
                  They'll use the review defaults you just chose.
                </p>
                <div className="github-connected">
                  <span className="check-disc">
                    <Icon name="check" />
                  </span>
                  <div>
                    <strong>
                      {workspace.repositoriesError
                        ? "GitHub access needs attention"
                        : "GitHub App connected"}
                    </strong>
                    <p>{workspace.githubMessage}</p>
                  </div>
                  <Status
                    state={
                      workspace.repositoriesError ? "interrupted" : "healthy"
                    }
                  >
                    {workspace.repositoriesError
                      ? "Needs attention"
                      : "Connected"}
                  </Status>
                </div>
                {(workspace.repositoriesError ||
                  workspace.repositoriesIncomplete ||
                  !repositories.length) && (
                  <p className="workspace-error" role="alert">
                    {workspace.githubMessage}{" "}
                    <button
                      className="text-button"
                      onClick={() => void refreshStatus()}
                    >
                      Refresh repositories
                    </button>
                  </p>
                )}
                <div className="repo-list">
                  {repositories.map((name) => (
                    <div className="repo-row" key={name}>
                      <Icon name="repositories" />
                      <div>
                        <strong>{name}</strong>
                        <span
                          className={`inheritance-badge ${Object.keys(overrides[name] || {}).length ? "custom" : ""}`}
                        >
                          {Object.keys(overrides[name] || {}).length
                            ? "Repository overrides"
                            : "Installation defaults"}
                        </span>
                      </div>
                      <button
                        className="text-button"
                        onClick={() => onRepository(name)}
                      >
                        Customize <Icon name="chevron" />
                      </button>
                    </div>
                  ))}
                </div>
                <div className="repository-access-actions">
                  {githubSettingsURL && (
                    <a
                      className="text-button manage-repos"
                      href={githubSettingsURL}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      {workspace.githubPermissionsURL
                        ? "Open GitHub App permissions"
                        : "Manage repository access in GitHub"}{" "}
                      <Icon name="external" />
                    </a>
                  )}
                  <button
                    className="text-button manage-repos"
                    disabled={pending}
                    onClick={() => void refreshStatus()}
                  >
                    Refresh repositories
                  </button>
                </div>
                <div className="context-note">
                  <Icon name="branch" />
                  <p>
                    New pull requests in these repositories will use your
                    enabled reviewers. You can change defaults and repository
                    overrides later.
                  </p>
                </div>
              </>
            )}
            {step === 4 && (
              <>
                <div className="finish-icon">
                  <Icon name={ready ? "check" : "alert"} />
                </div>
                <h1 id="step-title" tabIndex={-1}>
                  {ready
                    ? "You're ready for reviews"
                    : "A little more setup is needed"}
                </h1>
                <p className="step-intro">
                  {ready
                    ? "Your infrastructure is running and your review configuration is in place. You can review an open pull request now, or skip this and start one later from the dashboard."
                    : !workspace.accountLinked
                      ? "Connect your MAR account to finish setup. Your review choices are saved."
                      : readiness.message ||
                        "Check your provider connections and repository settings before starting a review."}
                </p>
                {!workspace.accountLinked && (
                  <AccountConnectionCard onRefresh={onRefresh} />
                )}
                <p className="first-review-note">
                  Your first review will confirm the selected agents can run and
                  publish results. Starting it uses your connected provider
                  accounts.
                </p>
                <button
                  className="text-button"
                  disabled={pending}
                  onClick={() => void finishLater()}
                >
                  Skip for now <Icon name="chevron" />
                </button>
              </>
            )}
          </div>
          <footer className="wizard-actions">
            <div>
              {step > 0 && (
                <button
                  className="button button-secondary back"
                  disabled={pending}
                  onClick={() => go(step - 1)}
                >
                  <Icon name="arrow" /> Back
                </button>
              )}
              {blocker ? (
                <span className="action-blocker" id="wizard-blocker">
                  {blocker}
                </span>
              ) : (
                <span>
                  {step === 0
                    ? "Your installation is already complete."
                    : "You can change these settings later."}
                </span>
              )}
            </div>
            <button
              className="button button-primary"
              aria-describedby={blocker ? "wizard-blocker" : undefined}
              disabled={pending || (step === 4 ? !ready : !canContinue)}
              onClick={() => void continueSetup()}
            >
              {pending
                ? "Saving…"
                : [
                    "Set up reviews",
                    "Configure reviewers",
                    "Confirm repositories",
                    "Finish setup",
                    "Choose a pull request",
                  ][step]}
              <Icon name="arrow" />
            </button>
          </footer>
        </main>
      </div>
      <WorkspaceFooter />
    </div>
  );
}
// An unrenamed default reviewer's stored label is its provider ID; show the
// provider's name instead, unless another reviewer already uses that name.
// Labels the operator wrote are shown as written.
function reviewerTitle(r: ReviewerConfig, reviewers: ReviewerConfig[]) {
  return r.label === r.provider.toLowerCase() &&
    !reviewers.some((other) => other.label === r.provider)
    ? r.provider
    : r.label;
}

// Names differing only in case read as one reviewer, so a new reviewer
// avoids them; an unrenamed default reviewer is shown by provider name.
function uniqueLabel(provider: string, labels: string[]) {
  const taken = new Set(labels.map((label) => label.toLowerCase()));
  let label = provider,
    suffix = 1;
  while (taken.has(label.toLowerCase())) label = provider + " " + ++suffix;
  return label;
}

function readRoute(): { view: View; repository: string | null } {
  const [section, ...rest] = location.hash.slice(1).split("/");
  return {
    view:
      section === "setup" || navItems.some((n) => n.id === section)
        ? (section as View)
        : "reviews",
    repository:
      section === "repositories" && rest.length ? rest.join("/") : null,
  };
}
function message(error: unknown) {
  return error instanceof Error
    ? error.message
    : "The operation failed. Retry shortly.";
}
function App({ initial }: { initial: Workspace }) {
  const [snapshot, setSnapshot] = useState(initial);
  const [route, setRoute] = useState(() =>
    !location.hash &&
    initial.installed &&
    !initial.ready &&
    initial.revision === 0
      ? { view: "setup" as View, repository: null }
      : readRoute(),
  );
  const [setupRepository, setSetupRepository] = useState<string | null>(null);
  const { view, repository } = route;
  const [reviews, setReviews] = useState<Review[]>([]);
  const reviewsRef = useRef(reviews);
  const historyRequest = useRef(0);
  const historyBusy = useRef(false);
  const historyVisited = useRef(false);
  const historyLoad = useRef<AbortController | null>(null);
  // When the current startup was first seen. Background polls are bounded by
  // the loading deadline from this moment; each user-started request also has
  // its own deadline.
  const startupSince = useRef<number | null>(null);
  // The loading deadline was reached. Background polls keep that error rather
  // than restarting startup progress, until a read succeeds without a resume
  // or the user starts a load.
  const historyTimedOut = useRef(false);
  // When a resume was last seen. A startup not seen for a whole loading budget
  // (for example while the user was away from Reviews) is a new one.
  const lastResume = useRef<number | null>(null);
  const statusRefreshOffset = useRef(0);
  useEffect(() => {
    reviewsRef.current = reviews;
  }, [reviews]);
  const [historyError, setHistoryError] = useState<{
    message: string;
    githubAccessFailed: boolean;
  } | null>(null);
  const [historyMessage, setHistoryMessage] = useState("");
  const [activeIncomplete, setActiveIncomplete] = useState(false);
  const [historyLoading, setHistoryLoading] = useState(true);
  const [infrastructureStarted, setInfrastructureStarted] = useState<
    number | null
  >(null);
  const [loadedMore, setLoadedMore] = useState(false);
  const [nextCursor, setNextCursor] = useState("");
  const [filters, setFilters] = useState({
    tab: "all",
    search: "",
    repo: "all",
    period: "7",
  });
  const [selected, setSelected] = useState<Review | null>(null);
  const [picker, setPicker] = useState(false);
  const [flow, setFlow] = useState<ConnectionFlow | null>(null);
  const [actionError, setActionError] = useState("");
  const secondaryRefresh = useRef<AbortController | null>(null);
  const [refreshingWorkspace, setRefreshingWorkspace] = useState(false);
  const [toast, setToast] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const connections = Object.fromEntries(
    snapshot.connections.map((c) => [c.provider, c.connected]),
  );
  const refresh = async (signal?: AbortSignal) => {
    const fresh = await request<Workspace>("/api/workspace", undefined, signal);
    if (!signal?.aborted) setSnapshot(fresh);
    return fresh;
  };
  // Refresh installation details without replacing settings drafts or review
  // history. A foreground workspace refresh supersedes an outstanding poll.
  useEffect(() => {
    const controller = new AbortController();
    const timer = setInterval(async () => {
      if (document.hidden) return;
      try {
        const { update, accountWarning, accountMessage } =
          await request<Workspace>(
            "/api/workspace",
            undefined,
            AbortSignal.any([controller.signal, AbortSignal.timeout(30000)]),
          );
        if (!controller.signal.aborted)
          setSnapshot((current) => ({
            ...current,
            update,
            accountWarning,
            accountMessage,
          }));
      } catch (error) {
        if (!controller.signal.aborted)
          console.warn("Installation status refresh failed", message(error));
      }
    }, 60000);
    return () => {
      clearInterval(timer);
      controller.abort();
    };
  }, [snapshot.update, snapshot.accountWarning]);
  const refreshSecondaryPage = async () => {
    if (secondaryRefresh.current) return;
    const controller = new AbortController();
    secondaryRefresh.current = controller;
    setActionError("");
    setRefreshingWorkspace(true);
    try {
      await refresh(controller.signal);
    } catch (error) {
      if (!controller.signal.aborted) setActionError(message(error));
    } finally {
      if (!controller.signal.aborted) {
        secondaryRefresh.current = null;
        setRefreshingWorkspace(false);
      }
    }
  };
  type CatalogResponse = { providers: NonNullable<Workspace["catalog"]> };
  const applyCatalog = (response: CatalogResponse) =>
    setSnapshot((current) => {
      const models = { ...current.models };
      for (const provider of response.providers) {
        if (provider.updated > 0)
          models[
            providerNames.find(
              (name) => providerKey(name) === provider.provider,
            )!
          ] = { models: provider.models, efforts: provider.efforts };
      }
      return { ...current, catalog: response.providers, models };
    });
  const checkModels = async () =>
    applyCatalog(await request<CatalogResponse>("/settings/models"));
  const refreshModels = async () => {
    try {
      applyCatalog(
        await request<CatalogResponse>("/settings/models/refresh", {
          csrf: snapshot.csrf,
        }),
      );
    } catch (error) {
      try {
        applyCatalog(await request<CatalogResponse>("/settings/models"));
      } catch {
        /* Keep prior options and surface the original failed request. */
      }
      throw error;
    }
  };
  useEffect(() => {
    if (!snapshot.catalog?.some((provider) => provider.refreshing)) return;
    const controller = new AbortController();
    const timer = setTimeout(() => {
      request<CatalogResponse>("/settings/models", undefined, controller.signal)
        .then(applyCatalog)
        .catch((error) => {
          if (!controller.signal.aborted) setActionError(message(error));
        });
    }, 3000);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [snapshot.catalog]);
  const save = async (
    config: ConfigOverrides,
    revision: number,
    repositoryName?: string,
  ) => {
    const repo = repositoryName
      ? snapshot.repositories.find((r) => r.name === repositoryName)
      : null;
    if (repositoryName && !repo)
      throw new Error("Repository access changed. Reload the repository list.");
    const result = await request<{ revision: number; config: ConfigOverrides }>(
      "/api/workspace/settings",
      {
        csrf: snapshot.csrf,
        revision: String(revision),
        repository: repo ? String(repo.id) : "",
        config: JSON.stringify(config),
      },
    );
    setSnapshot((current) =>
      current
        ? {
            ...current,
            revision: result.revision,
            ...(repo
              ? {
                  repositories: current.repositories.map((r) =>
                    r.id === repo.id ? { ...r, overrides: result.config } : r,
                  ),
                }
              : { defaults: result.config as ReviewConfig }),
          }
        : current,
    );
    try {
      await refresh();
    } catch (error) {
      setActionError(
        "Settings were saved, but current readiness could not be loaded. " +
          message(error),
      );
    }
    return result.revision;
  };
  const loadReviews = async (
    cursor = "",
    signal?: AbortSignal,
    refresh = false,
  ) => {
    const requestID = ++historyRequest.current;
    // Each load owns its retries; a newer load or unmount cancels them.
    historyLoad.current?.abort();
    const controller = new AbortController();
    historyLoad.current = controller;
    const cancel = () => controller.abort(signal?.reason);
    if (signal?.aborted) cancel();
    else signal?.addEventListener("abort", cancel, { once: true });
    historyBusy.current = true;
    if (!refresh) {
      historyTimedOut.current = false;
      setHistoryLoading(true);
      setHistoryError(null);
    }
    const noteResume = () => {
      const now = performance.now();
      if (
        lastResume.current === null ||
        now - lastResume.current > REVIEW_HISTORY_DEADLINE
      ) {
        startupSince.current = null;
        historyTimedOut.current = false;
      }
      lastResume.current = now;
    };
    const markInfrastructureStarting = () => {
      if (!controller.signal.aborted && requestID === historyRequest.current) {
        noteResume();
        startupSince.current ??= performance.now();
        // Startup progress is the current state; an earlier error is stale.
        setHistoryError(null);
        setInfrastructureStarted(startupSince.current);
      }
    };
    let resumingRefresh = false;
    let sawResume = false;
    const isResuming = (error: unknown) =>
      error instanceof APIError && error.code === "review_history_loading";
    // A background poll that finds the store resuming keeps cached rows under
    // startup progress, until the same deadline a foreground load has.
    const resumeInBackground = (error: unknown) => {
      if (!isResuming(error)) return false;
      sawResume = true;
      noteResume();
      if (
        startupSince.current !== null &&
        performance.now() - startupSince.current >= REVIEW_HISTORY_DEADLINE
      )
        historyTimedOut.current = true;
      if (historyTimedOut.current) return false;
      resumingRefresh = true;
      markInfrastructureStarting();
      return true;
    };
    const failure = (error: unknown) =>
      message(isResuming(error) ? reviewHistoryTimeout() : error);
    const updateReviewAccount = (githubReviewAccount?: string) => {
      if (githubReviewAccount)
        setSnapshot((current) =>
          current.githubReviewAccount === githubReviewAccount
            ? current
            : { ...current, githubReviewAccount },
        );
    };
    // A background refresh makes one attempt; the next poll is its retry.
    const read = <T,>(path: string) =>
      refresh
        ? request<T>(path, undefined, controller.signal)
        : requestReviewHistory<T>(
            path,
            controller.signal,
            markInfrastructureStarting,
          );
    try {
      const query = new URLSearchParams({ ...filters, cursor });
      const data = await read<ReviewList>("/api/workspace/reviews?" + query);
      const updates = data.reviews.map(presentReview);
      const notices = [data.message];
      if (refresh && loadedMore) {
        // A finished long-running review can fall beyond the first history
        // page. Confirm retained active rows without discarding loaded pages.
        const known = new Set(updates.map((review) => review.id));
        const missing = reviewsRef.current.filter(
          (review) =>
            !known.has(review.id) &&
            (review.state === "running" ||
              review.state === "queued" ||
              filters.tab === "attention"),
        );
        const start = statusRefreshOffset.current % Math.max(1, missing.length);
        const batch = [
          ...missing.slice(start),
          ...missing.slice(0, start),
        ].slice(0, 4);
        statusRefreshOffset.current = start + batch.length;
        await Promise.all(
          batch.map(async (review) => {
            try {
              const detail = await read<ReviewDetailData>(
                "/api/workspace/reviews/" +
                  encodeURIComponent(review.id) +
                  (review.execution
                    ? "?execution=" + encodeURIComponent(review.execution)
                    : ""),
              );
              updates.push(presentReview(detail.review));
            } catch (error) {
              // Startup progress covers a resuming row; the next poll retries.
              if (controller.signal.aborted || resumeInBackground(error))
                return;
              notices.push(`Review #${review.number}: ${failure(error)}`);
            }
          }),
        );
        if (missing.length > 4)
          notices.push(
            "Additional review statuses will refresh on the next check.",
          );
      }
      if (controller.signal.aborted || requestID !== historyRequest.current)
        return;
      updateReviewAccount(data.githubReviewAccount);
      setReviews((previous) => {
        const rows = cursor || (refresh && loadedMore) ? previous : [];
        return Array.from(
          new Map(
            [...rows, ...updates].map((review) => [review.id, review]),
          ).values(),
        )
          .filter((review) =>
            filters.tab === "running"
              ? review.state === "running" || review.state === "queued"
              : filters.tab === "attention"
                ? review.state === "interrupted"
                : true,
          )
          .sort((a, b) => Date.parse(b.startedAt) - Date.parse(a.startedAt));
      });
      if (!refresh || !loadedMore) setNextCursor(data.nextCursor);
      if (!refresh) setLoadedMore(!!cursor);
      setActiveIncomplete((previous) =>
        cursor || (refresh && loadedMore)
          ? previous || !!data.activeIncomplete
          : !!data.activeIncomplete,
      );
      setHistoryError(null);
      setHistoryMessage(notices.filter(Boolean).join(" "));
      if (!sawResume) {
        historyTimedOut.current = false;
        lastResume.current = null;
      }
    } catch (error) {
      if (controller.signal.aborted || requestID !== historyRequest.current)
        return;
      // A resume skips this refresh; rows from the last successful load stay.
      if (refresh && resumeInBackground(error)) return;
      if (error instanceof ReviewHistoryTimeout) historyTimedOut.current = true;
      const githubAccessFailed =
        error instanceof APIError &&
        error.code === "reviews_repository_check_failed";
      if (githubAccessFailed) updateReviewAccount(error.githubReviewAccount);
      setHistoryError({ message: failure(error), githubAccessFailed });
    } finally {
      signal?.removeEventListener("abort", cancel);
      if (requestID === historyRequest.current) {
        historyLoad.current = null;
        historyBusy.current = false;
        // A cancelled load is replaced at once, so keep its loading state.
        if (!controller.signal.aborted) setHistoryLoading(false);
        if (!controller.signal.aborted && !resumingRefresh) {
          startupSince.current = null;
          setInfrastructureStarted(null);
        }
      }
    }
  };
  useEffect(() => () => historyLoad.current?.abort(), []);
  useEffect(() => {
    if (view !== "reviews") return;
    historyVisited.current = true;
    const controller = new AbortController();
    const timer = setTimeout(
      () => void loadReviews("", controller.signal),
      filters.search ? 250 : 0,
    );
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [filters.tab, filters.search, filters.repo, filters.period]);
  useEffect(() => {
    if (view !== "reviews" || historyVisited.current) return;
    historyVisited.current = true;
    const controller = new AbortController();
    void loadReviews("", controller.signal);
    return () => controller.abort();
  }, [view]);
  useEffect(() => {
    if (view !== "reviews") return;
    const controller = new AbortController();
    const timer = setInterval(() => {
      if (!historyBusy.current) void loadReviews("", controller.signal, true);
    }, 15000);
    return () => {
      clearInterval(timer);
      controller.abort();
    };
  }, [
    view,
    loadedMore,
    filters.tab,
    filters.search,
    filters.repo,
    filters.period,
  ]);
  useEffect(() => {
    const update = () => {
      setSetupRepository(null);
      setRoute(readRoute());
      setSelected(null);
      setPicker(false);
      setFlow(null);
      setActionError("");
    };
    window.addEventListener("hashchange", update);
    return () => window.removeEventListener("hashchange", update);
  }, []);
  useEffect(() => {
    if (view === "reviews" || view === "setup") return;
    void refreshSecondaryPage();
    return () => {
      secondaryRefresh.current?.abort();
      secondaryRefresh.current = null;
    };
  }, [view]);
  useEffect(() => {
    document.title = `${view === "setup" ? "Set up your reviews" : repository || navItems.find((n) => n.id === view)!.label} · MAR workspace`;
    document.getElementById("main")?.focus();
    window.scrollTo(0, 0);
  }, [view, repository]);
  useEffect(() => {
    if (!toast) return;
    const timer = setTimeout(() => setToast(""), 7000);
    return () => clearTimeout(timer);
  }, [toast]);
  const updateConnection = (value: ConnectionFlow) => {
    // Keep the confirmed status even if refreshing workspace readiness fails.
    const checkedAt = new Date().toISOString();
    setSnapshot((current) => ({
      ...current,
      connections: current.connections.map((c) =>
        c.provider === value.Name
          ? {
              provider: value.Name,
              attempt: value.Attempt,
              connected: value.Connected,
              state: value.State,
              message: value.Message,
              start: value.Start,
              disconnect: value.Disconnect,
              refresh: shouldPollConnection(value),
              checkedAt,
            }
          : c,
      ),
    }));
  };
  const onConnectionStatus = (value: ConnectionFlow) => {
    setFlow((current) =>
      current?.Provider === value.Provider ? value : current,
    );
    const row = snapshot.connections.find((c) => c.provider === value.Name);
    if (
      row?.attempt !== value.Attempt ||
      row?.state !== value.State ||
      !shouldPollConnection(value)
    ) {
      updateConnection(value);
    }
    if (!value.Refresh)
      void refresh().catch((error) => setActionError(message(error)));
  };
  const connectionAction = async (
    name: string,
    action: "connect" | "reconnect" | "disconnect" | "check" | "status",
  ) => {
    if (busy) return;
    if (
      action === "disconnect" &&
      !window.confirm(
        `Disconnect ${name} and remove its saved credentials? This may interrupt active reviews using this account.`,
      )
    )
      return;
    setBusy(name);
    setActionError("");
    try {
      const current = snapshot.connections.find((c) => c.provider === name);
      const result = await request<ConnectionFlow>(
        "/api/workspace/connections/" + providerKey(name),
        action === "status"
          ? undefined
          : {
              csrf: snapshot.csrf,
              action:
                action === "connect" || action === "reconnect"
                  ? "start"
                  : action,
              attempt: current?.attempt || "",
            },
      );
      setFlow(result);
      updateConnection(result);
      await refresh();
    } catch (error) {
      setActionError(message(error));
    } finally {
      setBusy(null);
    }
  };
  const respondToConnection = async (response: string) => {
    if (!flow || busy) return;
    setBusy(flow.Name);
    try {
      const result = await request<ConnectionFlow>(
        "/api/workspace/connections/" + flow.Provider,
        {
          csrf: snapshot.csrf,
          action: "respond",
          attempt: flow.Attempt,
          response,
        },
      );
      setFlow((current) =>
        current?.Provider === flow.Provider && current.Attempt === flow.Attempt
          ? result
          : current,
      );
      updateConnection(result);
      await refresh();
    } catch (error) {
      setActionError(message(error));
      throw error;
    } finally {
      setBusy(null);
    }
  };
  const readiness = workspaceReadiness(snapshot);
  return (
    <WorkspaceContext.Provider value={snapshot}>
      <WorkspaceActionsContext.Provider value={{ refreshModels, checkModels }}>
        {(view === "setup" || view === "connections") &&
          snapshot.connections.map((connection) => {
            if (busy === connection.provider) return null;
            const provider = providerKey(connection.provider);
            const panel = flow?.Provider === provider ? flow : null;
            if (panel ? !shouldPollConnection(panel) : !connection.refresh)
              return null;
            return (
              <ConnectionPoll
                key={`${provider}/${panel?.Attempt ?? connection.attempt}`}
                provider={provider}
                onStatus={onConnectionStatus}
                onError={setActionError}
              />
            );
          })}
        {view === "setup" ? (
          <>
            {actionError && (
              <div className="workspace-error" role="alert">
                {actionError}
              </div>
            )}
            <InstallationAlerts />
            <SetupWalkthrough
              onSave={save}
              onRefresh={refresh}
              onConnectionAction={connectionAction}
              onRepository={setSetupRepository}
              onFinish={() => {
                location.hash = "reviews";
              }}
              onReview={() => setPicker(true)}
              readiness={readiness}
              busy={busy}
            />
            {flow && (
              <Modal
                title={flow.Name + " connection"}
                onClose={() => setFlow(null)}
              >
                <div className="standard-modal-content">
                  <ConnectionPanel
                    key={`${flow.Provider}/${flow.Attempt}`}
                    busy={busy !== null}
                    flow={flow}
                    onRespond={respondToConnection}
                  />
                  {flow.Connected && (
                    <button
                      className="button button-primary"
                      onClick={() => setFlow(null)}
                    >
                      Done
                    </button>
                  )}
                  {actionError && (
                    <p className="workspace-error" role="alert">
                      {actionError}
                    </p>
                  )}
                </div>
              </Modal>
            )}
          </>
        ) : (
          <Shell
            pendingCount={
              filters.tab === "all" &&
              !filters.search &&
              filters.repo === "all" &&
              !historyLoading &&
              !historyError &&
              !activeIncomplete
                ? reviews.filter(
                    (r) => r.state === "running" || r.state === "queued",
                  ).length
                : undefined
            }
            view={view}
            repository={repository}
            onNavigate={(value) => {
              location.hash = value;
            }}
            onInstallation={() => {
              location.hash = "installation";
            }}
          >
            {actionError && (
              <div className="workspace-error" role="alert">
                {actionError}
                <button
                  className="text-button"
                  onClick={() => setActionError("")}
                >
                  Dismiss
                </button>
              </div>
            )}
            {view === "reviews" ? (
              <>
                {snapshot.installed && !snapshot.ready && (
                  <div className="setup-resume">
                    <div>
                      <strong>Finish setting up your reviews</strong>
                      <p>
                        Your installation is running. Continue connecting
                        providers and choosing your reviewers.
                      </p>
                    </div>
                    <a
                      className="button button-primary"
                      href="#setup/connections"
                    >
                      Continue setup <Icon name="arrow" />
                    </a>
                  </div>
                )}
                <ReviewsPage
                  reviews={reviews}
                  readiness={
                    historyError?.githubAccessFailed
                      ? { ready: false, message: historyError.message }
                      : readiness
                  }
                  onOpen={setSelected}
                  onNew={() => setPicker(true)}
                  onInstallation={() => {
                    location.hash = "installation";
                  }}
                  filters={filters}
                  onFilters={setFilters}
                  loading={historyLoading}
                  failed={!!historyError || activeIncomplete}
                  infrastructureStarted={infrastructureStarted}
                />
                {historyMessage && (
                  <p role="status" className="muted">
                    {historyMessage}
                  </p>
                )}
                {activeIncomplete && !historyError && (
                  <button
                    className="button button-secondary"
                    disabled={historyLoading}
                    onClick={() => void loadReviews()}
                  >
                    Retry loading reviews
                  </button>
                )}
                {historyLoading && infrastructureStarted === null && (
                  <p role="status" className="loading-history">
                    <span className="loading-spinner" aria-hidden="true" />
                    Loading your reviews…
                  </p>
                )}
                {historyError && (
                  <div className="workspace-error" role="alert">
                    {historyError.message}
                    <button
                      className="button button-secondary"
                      onClick={() => void loadReviews()}
                    >
                      Retry loading reviews
                    </button>
                  </div>
                )}
                {nextCursor && (
                  <button
                    className="button button-secondary"
                    disabled={historyLoading}
                    onClick={() => void loadReviews(nextCursor)}
                  >
                    Load more reviews
                  </button>
                )}
              </>
            ) : (
              <SecondaryPage
                view={view}
                readiness={readiness}
                defaults={snapshot.defaults}
                connections={connections}
                revision={snapshot.revision}
                onDefaultsSave={save}
                onRepository={(name) => {
                  location.hash = `repositories/${name}`;
                }}
                onRefreshRepositories={() => void refreshSecondaryPage()}
                refreshingRepositories={refreshingWorkspace}
                onConnectionAction={connectionAction}
                connectionCheckedAt={Object.fromEntries(
                  snapshot.connections.map((c) => [
                    c.provider,
                    relativeTime(c.checkedAt),
                  ]),
                )}
                flow={flow}
                onRespond={respondToConnection}
                busy={busy}
              />
            )}
          </Shell>
        )}
        {(setupRepository || (view === "repositories" && repository)) &&
          (() => {
            const name = setupRepository || repository!;
            const row = snapshot.repositories.find((r) => r.name === name);
            const close = () => {
              if (setupRepository) setSetupRepository(null);
              else location.hash = "repositories";
            };
            return (
              <Modal
                repository
                title={name + " review settings"}
                onClose={close}
              >
                {row ? (
                  <RepositoryDetails
                    repository={name}
                    defaults={snapshot.defaults}
                    saved={row.overrides}
                    connections={connections}
                    revision={snapshot.revision}
                    onSave={(config, revision) => save(config, revision, name)}
                  />
                ) : (
                  <div className="standard-modal-content">
                    <h2>Repository not found</h2>
                    <p>
                      Reload the repository list or check GitHub App access.
                    </p>
                  </div>
                )}
              </Modal>
            );
          })()}
        {selected && (
          <ReviewDetail review={selected} onClose={() => setSelected(null)} />
        )}
        {picker && (
          <PullRequestPicker
            onClose={() => setPicker(false)}
            onSkip={
              view === "setup"
                ? () => {
                    setPicker(false);
                    location.hash = "reviews";
                  }
                : undefined
            }
            onStarted={(review) => {
              setPicker(false);
              if (view === "setup") {
                history.replaceState(null, "", "#reviews");
                setRoute(readRoute());
              } else void loadReviews();
              setSelected(presentReview(review));
            }}
          />
        )}
        {toast && (
          <div className="toast" role="status">
            {toast}
            <button
              className="icon-button"
              aria-label="Dismiss notification"
              onClick={() => setToast("")}
            >
              <Icon name="close" />
            </button>
          </div>
        )}
      </WorkspaceActionsContext.Provider>
    </WorkspaceContext.Provider>
  );
}
function WorkspaceErrorView({
  title,
  detail,
  onRetry,
}: {
  title: string;
  detail: string;
  onRetry?: () => void;
}) {
  const csrf =
    document.querySelector<HTMLMetaElement>('meta[name="mar-csrf"]')?.content ||
    "";
  return (
    <div className="startup-error">
      <img src="/assets/logo.svg" alt="MAR" width="40" />
      <h1>{title}</h1>
      <p role="alert">{detail}</p>
      <div className="startup-error-actions">
        {onRetry && (
          <button className="button button-primary" onClick={onRetry}>
            Try again
          </button>
        )}
        <button
          className={
            onRetry ? "button button-secondary" : "button button-primary"
          }
          onClick={() => location.reload()}
        >
          Reload workspace
        </button>
      </div>
      <a href="/settings">Open saved review settings</a>
      <form method="post" action="/auth/logout">
        <input type="hidden" name="csrf" value={csrf} />
        <button className="text-button">Sign out</button>
      </form>
    </div>
  );
}

class DashboardErrorBoundary extends Component<
  { children: ReactNode },
  { error: Error | null }
> {
  state: { error: Error | null } = { error: null };

  static getDerivedStateFromError(error: Error) {
    return { error };
  }

  componentDidCatch(error: Error, _info: ErrorInfo) {
    console.error("Dashboard render error:", error.message);
  }

  render() {
    if (this.state.error) {
      return (
        <WorkspaceErrorView
          title="Something went wrong in your workspace"
          detail={
            this.state.error.message ||
            "An unexpected error interrupted rendering. Try again or reload the workspace."
          }
          onRetry={() => this.setState({ error: null })}
        />
      );
    }
    return this.props.children;
  }
}

async function boot() {
  const root = createRoot(document.getElementById("dashboard-root")!);
  try {
    const embedded = document.getElementById("workspace-bootstrap");
    const data: Workspace = embedded
      ? JSON.parse(embedded.textContent || "null")
      : await request<Workspace>("/api/workspace");
    if (!data || typeof data !== "object")
      throw new Error(
        "The initial workspace data could not be read. Reload to retry.",
      );
    root.render(
      <DashboardErrorBoundary>
        <App initial={data} />
      </DashboardErrorBoundary>,
    );
  } catch (error) {
    root.render(
      <WorkspaceErrorView
        title="Your workspace could not be loaded"
        detail={message(error)}
      />,
    );
  }
}
void boot();
