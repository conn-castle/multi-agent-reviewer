import {
  createContext,
  useContext,
  useEffect,
  useId,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { createRoot } from "react-dom/client";
import { createPortal } from "react-dom";
import { InfrastructureStartup } from "./InfrastructureStartup";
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
type View = (typeof navItems)[number]["id"];

function Modal({
  title,
  children,
  onClose,
  wide = false,
}: {
  title: string;
  children: ReactNode;
  onClose: () => void;
  wide?: boolean;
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
      className={`modal ${wide ? "drawer" : ""}`}
      aria-label={title}
      onCancel={onClose}
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div className="modal-shell">
        <header className="modal-bar">
          <span>{title}</span>
          <button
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
  view: View;
  onNavigate: (v: View) => void;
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
                  <span className="nav-count">{pendingCount}</span>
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
        <main id="main" tabIndex={-1}>
          {children}
        </main>
        <footer className="workspace-footer">
          <span>Multi-Agent Reviewer</span>
          <span>Reviews run in your AWS account.</span>
        </footer>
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
  return (
    <>
      <div className="page-heading">
        <div>
          <div className="heading-eyebrow">YOUR REVIEW WORKSPACE</div>
          <h1>Reviews</h1>
          <p>Independent perspectives. One review in GitHub.</p>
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
            Happening now{" "}
            <span>
              {reviews.filter((review) => review.state !== "complete").length}
            </span>
          </h2>
          <span>Within your current filters</span>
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
              <table>
                <thead>
                  <tr>
                    <th>Pull request</th>
                    <th>Agents</th>
                    <th>Status</th>
                    <th className="findings-heading">Findings</th>
                    <th>Started</th>
                    <th>
                      <span className="sr-only">Open review</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {visible.map((r) => (
                    <tr key={r.id}>
                      <td>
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
                      <td>
                        <ProviderStack names={r.agents} />
                      </td>
                      <td>
                        <Status state={r.state} />
                      </td>
                      <td className="findings-cell">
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
                      <td className="time-cell">{r.time}</td>
                      <td>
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
                      : "No matching reviews"}
                </h3>
                <p>
                  {loading
                    ? "Fetching current review state…"
                    : failed
                      ? "Retry loading reviews below."
                      : "Start a pull-request review or change your filters."}
                </p>
                <button
                  className="button button-secondary"
                  onClick={() => {
                    setSearch("");
                    setRepo("all");
                    setTab("all");
                    setPeriod("7");
                  }}
                >
                  Clear filters
                </button>
              </div>
            )}
            <div
              className="table-footer"
              hidden={infrastructureStarted !== null && !visible.length}
            >
              <span role="status">
                {visible.length} {visible.length === 1 ? "review" : "reviews"}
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
                          {finding.sources.length} independent sources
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
}: {
  onClose: () => void;
  onStarted: (review: ReviewSummary) => void;
}) {
  const workspace = useWorkspace();
  const [repository, setRepository] = useState(
    workspace.repositories[0]?.name || "",
  );
  const [pulls, setPulls] = useState<PullRequest[]>([]);
  const [selected, setSelected] = useState<number | null>(null);
  const [loading, setLoading] = useState(false);
  const [starting, setStarting] = useState(false);
  const startRequest = useRef<{ key: string; id: string } | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    if (!repository) return;
    const controller = new AbortController();
    setLoading(true);
    setSelected(null);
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
                  onChange={() => setSelected(pr.number)}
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
        <div className="modal-actions">
          <button className="button button-secondary" onClick={onClose}>
            Cancel
          </button>
          <button
            className="button button-primary"
            disabled={!selected || starting}
            onClick={async () => {
              if (!selected) return;
              const key = repository + "#" + selected;
              if (startRequest.current?.key !== key)
                startRequest.current = { key, id: crypto.randomUUID() };
              setStarting(true);
              setError("");
              try {
                onStarted(
                  await request<ReviewSummary>("/api/workspace/reviews/start", {
                    csrf: workspace.csrf,
                    repository,
                    pull: String(selected),
                    request: startRequest.current.id,
                  }),
                );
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
function ConnectionPanel({
  flow,
  onRespond,
}: {
  flow: ConnectionFlow;
  onRespond: (response: string) => Promise<void>;
}) {
  const [response, setResponse] = useState("");
  const [submitting, setSubmitting] = useState(false);
  return (
    <section className="connection-panel" aria-live="polite">
      <h2>{flow.State}</h2>
      <p>{flow.Message}</p>
      {flow.Code && <p className="approval-code">{flow.Code}</p>}
      {flow.URL && (
        <a
          href={flow.URL}
          target="_blank"
          rel="noopener noreferrer"
          className="button button-primary"
        >
          Open {flow.Name} approval page
          <Icon name="external" />
        </a>
      )}
      {flow.Response && (
        <form
          onSubmit={async (event) => {
            event.preventDefault();
            setSubmitting(true);
            try {
              await onRespond(response);
              setResponse("");
            } catch {
              /* The parent retains the actionable error and current response. */
            } finally {
              setSubmitting(false);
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
            disabled={submitting}
            className="button button-primary"
          >
            Complete connection
          </button>
        </form>
      )}
      {flow.Refresh && !flow.Response && (
        <p role="status">Checking connection progress automatically…</p>
      )}
    </section>
  );
}

function InstallationPage({
  readiness,
}: {
  readiness: { ready: boolean; message: string };
}) {
  const workspace = useWorkspace();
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
            <dt>Administrator</dt>
            <dd>@{workspace.owner.login}</dd>
          </div>
          <div>
            <dt>GitHub App</dt>
            <dd>Connected GitHub App</dd>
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
            <p>{readiness.message} Provider usage limits are separate.</p>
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
        document.body,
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
    ? model.match(/-(low|medium|high)$/)?.[1]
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
  if (!models.includes(selection.model))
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
      triggerLabel={fixed ? `${effortLabel(fixed)} · fixed` : undefined}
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
  normalize: "Normalize findings",
  combine: "Combine findings",
  followups: "Automatic follow-up reviews",
};
function ModelCatalogControls() {
  const workspace = useWorkspace();
  const actions = useContext(WorkspaceActionsContext);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  if (!workspace.catalog || !actions) return null;
  const refreshing = workspace.catalog.some((provider) => provider.refreshing);
  return (
    <div className="catalog-controls">
      <div>
        <strong>Native model choices</strong>
        <p>
          {refreshing
            ? "Refreshing model choices…"
            : "Choices refresh automatically each day. Custom model IDs are also supported."}
        </p>
      </div>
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
              "Model refresh could not be confirmed. Existing choices are retained. Check model status below, then retry the same refresh.",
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
      <details>
        <summary>Model status</summary>
        {workspace.catalog.map((provider) => (
          <p key={provider.provider}>
            <strong>{provider.provider}</strong> · {provider.message}
          </p>
        ))}
      </details>
      {error && (
        <p className="workspace-error" role="alert">
          {error}
        </p>
      )}
    </div>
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
                  <p>Group overlapping findings into one review for GitHub.</p>
                )}
                {block === "followups" && (
                  <p>Limit automatic reviews after the first full review.</p>
                )}
              </div>
              {repository && (
                <span
                  className={`inheritance-badge ${inherited ? "" : "custom"}`}
                >
                  {inherited ? "Installation defaults" : "Repository override"}
                </span>
              )}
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
                    ? "normalization"
                    : block === "combine"
                      ? "combination"
                      : "follow-ups"}
              </label>
            )}
            <fieldset disabled={inherited} className="editor-fields">
              <legend className="sr-only">{configBlockTitles[block]}</legend>
              {block === "reviewers" ? (
                <div className="reviewer-edit-list">
                  <div className="reviewer-table-wrap">
                    <table className="reviewer-table">
                      <thead>
                        <tr>
                          <th>
                            <span className="sr-only">Enabled</span>
                          </th>
                          <th>Reviewer name</th>
                          <th>Model</th>
                          <th>Reasoning</th>
                          <th>Review intensity</th>
                          <th>Account</th>
                          <th>
                            <span className="sr-only">Remove</span>
                          </th>
                        </tr>
                      </thead>
                      <tbody>
                        {effective.reviewers.map((r) => (
                          <tr
                            key={r.id}
                            className={r.enabled ? "" : "reviewer-disabled"}
                          >
                            <td>
                              <input
                                type="checkbox"
                                aria-label={`Enable ${r.label}`}
                                checked={r.enabled}
                                onChange={(e) =>
                                  updateReviewer(r.id, {
                                    enabled: e.target.checked,
                                  })
                                }
                              />
                            </td>
                            <td>
                              <div className="reviewer-name-cell">
                                <ProviderMark name={r.provider} />
                                <div>
                                  <input
                                    value={r.label}
                                    required
                                    maxLength={100}
                                    aria-label={`${r.label} reviewer name`}
                                    onChange={(e) =>
                                      updateReviewer(r.id, {
                                        label: e.target.value,
                                      })
                                    }
                                  />
                                  {r.label !== r.provider && (
                                    <span>{r.provider}</span>
                                  )}
                                </div>
                              </div>
                            </td>
                            <td>
                              <ModelChoice
                                label={`${r.label} model`}
                                selection={r}
                                disabled={inherited}
                                onChange={(selection) =>
                                  updateReviewer(r.id, selection)
                                }
                              />
                            </td>
                            <td>
                              <ReasoningChoice
                                label={`${r.label} reasoning`}
                                selection={r}
                                disabled={inherited}
                                onChange={(selection) =>
                                  updateReviewer(r.id, selection)
                                }
                              />
                            </td>
                            <td>
                              {r.provider === "Claude" ? (
                                <ChoiceMenu
                                  label={`${r.label} review intensity`}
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
                            <td>
                              <ConnectionPill
                                provider={r.provider}
                                connected={connections[r.provider]}
                              />
                            </td>
                            <td>
                              <button
                                type="button"
                                className="icon-button remove-reviewer"
                                title="Remove reviewer; Save applies the change"
                                aria-label={`Remove ${r.label} reviewer`}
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
                              const labels = new Set(
                                effective.reviewers.map((r) => r.label),
                              );
                              const added = addProviders.map((provider) => {
                                let label = provider;
                                let suffix = 1;
                                while (labels.has(label))
                                  label = `${provider} ${++suffix}`;
                                labels.add(label);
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
                      review requests bypass this allowance without consuming or
                      resetting it. Running reviews keep their existing
                      settings.
                    </p>
                  </details>
                </>
              ) : (
                <div className="stage-table-wrap">
                  <table className="stage-table">
                    <thead>
                      <tr>
                        <th>Agent</th>
                        <th>Model</th>
                        <th>Reasoning</th>
                        <th>Account</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr>
                        <td>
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
                        <td>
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
                        <td>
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
                        <td>
                          <ConnectionPill
                            provider={effective[block].provider}
                            connected={connections[effective[block].provider]}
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
    <>
      <a href="#repositories" className="repository-back">
        <Icon name="arrow" />
        Back to repositories
      </a>
      <div className="page-heading repository-page-heading">
        <div>
          <div className="heading-eyebrow">REPOSITORY REVIEW SETTINGS</div>
          <h1>{repository}</h1>
          <p>
            Configure this repository. Each section inherits installation
            defaults until customized.
          </p>
        </div>
        <span
          className={`inheritance-badge ${Object.keys(saved).length ? "custom" : ""}`}
        >
          {Object.keys(saved).length
            ? "Repository overrides"
            : "Installation defaults"}
        </span>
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
    </>
  );
}

function SecondaryPage({
  view,
  onConnectionAction,
  connectionCheckedAt,
  defaults,
  repositories,
  onRepository,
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
  repositories: Record<string, ConfigOverrides>;
  onRepository: (name: string) => void;
  onDefaultsSave: (
    config: ConfigOverrides,
    revision: number,
  ) => Promise<number>;
  view: Exclude<View, "reviews">;
  onConnectionAction: (
    name: string,
    action: "connect" | "reconnect" | "disconnect" | "check",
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
      "Review the repositories connected through your GitHub App.",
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
      </div>
      {view === "connections" ? (
        <>
          <div className="section-heading">
            <h2>Account connections</h2>
            <span>
              {Object.values(connections).filter(Boolean).length} connected
            </span>
          </div>
          {flow && <ConnectionPanel flow={flow} onRespond={onRespond} />}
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
            <span>Connected through your GitHub App</span>
          </div>
          <div className="settings-list">
            {Object.entries(repositories).map(([n, overrides]) => (
              <button
                className="configuration-row repository-row"
                key={n}
                onClick={() => onRepository(n)}
              >
                <Icon name="repositories" />
                <div className="configuration-name">
                  <strong>{n}</strong>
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
              Your GitHub App controls repository access.
              <br />
              Repositories inherit installation defaults until you customize
              their review configuration.
            </p>
          </div>
        </>
      ) : null}
    </>
  );
}

function readRoute(): { view: View; repository: string | null } {
  const [section, ...rest] = location.hash.slice(1).split("/");
  return {
    view: navItems.some((n) => n.id === section)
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
  const [route, setRoute] = useState(readRoute);
  const { view, repository } = route;
  const [reviews, setReviews] = useState<Review[]>([]);
  const reviewsRef = useRef(reviews);
  const historyRequest = useRef(0);
  const historyBusy = useRef(false);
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
  const [historyError, setHistoryError] = useState("");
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
  const [toast, setToast] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const repositories = Object.fromEntries(
    snapshot.repositories.map((r) => [r.name, r.overrides]),
  );
  const connections = Object.fromEntries(
    snapshot.connections.map((c) => [c.provider, c.connected]),
  );
  const refresh = async () => {
    const fresh = await request<Workspace>("/api/workspace");
    setSnapshot(fresh);
    return fresh;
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
      setHistoryError("");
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
        setHistoryError("");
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
      setHistoryError("");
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
      setHistoryError(failure(error));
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
    if (view === "reviews") return;
    const controller = new AbortController();
    request<Workspace>("/api/workspace", undefined, controller.signal)
      .then(setSnapshot)
      .catch((error) => {
        if (!controller.signal.aborted) setActionError(message(error));
      });
    return () => controller.abort();
  }, [view]);
  useEffect(() => {
    document.title = `${repository || navItems.find((n) => n.id === view)!.label} · MAR workspace`;
    document.getElementById("main")?.focus();
    window.scrollTo(0, 0);
  }, [view, repository]);
  useEffect(() => {
    if (!toast) return;
    const timer = setTimeout(() => setToast(""), 7000);
    return () => clearTimeout(timer);
  }, [toast]);
  useEffect(() => {
    if (!flow?.Refresh || flow.Response) return;
    const controller = new AbortController();
    const timer = setTimeout(() => {
      request<ConnectionFlow>(
        "/api/workspace/connections/" + flow.Provider,
        undefined,
        controller.signal,
      )
        .then(async (value) => {
          setFlow(value);
          if (!value.Refresh) await refresh();
        })
        .catch((error) => {
          if (!controller.signal.aborted) setActionError(message(error));
        });
    }, 2000);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [flow]);
  const connectionAction = async (
    name: string,
    action: "connect" | "reconnect" | "disconnect" | "check",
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
        {
          csrf: snapshot.csrf,
          action:
            action === "connect" || action === "reconnect" ? "start" : action,
          attempt: current?.attempt || "",
        },
      );
      setFlow(result);
      await refresh();
    } catch (error) {
      setActionError(message(error));
    } finally {
      setBusy(null);
    }
  };
  const readiness = {
    ready: snapshot.ready,
    message: !snapshot.installed
      ? snapshot.installationMessage
      : snapshot.providerMessage ||
        (!snapshot.accountLinked
          ? snapshot.accountMessage
          : snapshot.githubMessage),
  };
  return (
    <WorkspaceContext.Provider value={snapshot}>
      <WorkspaceActionsContext.Provider value={{ refreshModels, checkModels }}>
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
          {view === "repositories" && repository ? (
            repositories[repository] ? (
              <RepositoryDetails
                key={repository}
                repository={repository}
                defaults={snapshot.defaults}
                saved={repositories[repository]}
                connections={connections}
                revision={snapshot.revision}
                onSave={(config, revision) =>
                  save(config, revision, repository)
                }
              />
            ) : (
              <>
                <a href="#repositories">Back to repositories</a>
                <h1>Repository not found</h1>
                <p>Reload the repository list or check GitHub App access.</p>
              </>
            )
          ) : view === "reviews" ? (
            <>
              <ReviewsPage
                reviews={reviews}
                readiness={readiness}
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
                  {historyError}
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
              repositories={repositories}
              connections={connections}
              revision={snapshot.revision}
              onDefaultsSave={save}
              onRepository={(name) => {
                location.hash = `repositories/${name}`;
              }}
              onConnectionAction={connectionAction}
              connectionCheckedAt={Object.fromEntries(
                snapshot.connections.map((c) => [
                  c.provider,
                  relativeTime(c.checkedAt),
                ]),
              )}
              flow={flow}
              onRespond={async (response) => {
                if (!flow) return;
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
                  setFlow(result);
                  await refresh();
                } catch (error) {
                  setActionError(message(error));
                  throw error;
                }
              }}
              busy={busy}
            />
          )}
        </Shell>
        {selected && (
          <ReviewDetail review={selected} onClose={() => setSelected(null)} />
        )}
        {picker && (
          <PullRequestPicker
            onClose={() => setPicker(false)}
            onStarted={(review) => {
              setPicker(false);
              setSelected(presentReview(review));
              void loadReviews();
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
    root.render(<App initial={data} />);
  } catch (error) {
    root.render(
      <div className="startup-error">
        <img src="/assets/logo.svg" alt="MAR" width="40" />
        <h1>Your workspace could not be loaded</h1>
        <p role="alert">{message(error)}</p>
        <button
          className="button button-primary"
          onClick={() => location.reload()}
        >
          Reload workspace
        </button>
        <a href="/settings">Open saved review settings</a>
        <form method="post" action="/auth/logout">
          <input
            type="hidden"
            name="csrf"
            value={
              document.querySelector<HTMLMetaElement>('meta[name="mar-csrf"]')
                ?.content || ""
            }
          />
          <button className="text-button">Sign out</button>
        </form>
      </div>,
    );
  }
}
void boot();
