export type Reviewer = {
  id: string;
  label: string;
  provider: string;
  model: string;
  reasoning: string;
  enabled: boolean;
  intensity?: string;
};
export type Stage = { provider: string; model: string; reasoning: string };
export type ReviewConfig = {
  reviewers: Reviewer[];
  normalize: Stage;
  // The workspace API uses the existing key for Consolidate.
  combine: Stage;
  followups: number;
};
export type ConfigOverrides = Partial<ReviewConfig>;
export type User = { id: number; login: string; type: string };
export type Connection = {
  refresh: boolean;
  provider: string;
  connected: boolean;
  state: string;
  message: string;
  attempt?: string;
  start: boolean;
  disconnect: boolean;
  checkedAt: string;
};
export type Workspace = {
  update?: {
    installed: string;
    available: string;
    url: string;
    phase: string;
    pending: number;
    action: string;
    blocker: string;
    checked: string;
    ready: boolean;
  };
  csrf: string;
  revision: number;
  user: User;
  owner: User;
  identity: { Account: string; Region: string; Administrator: string };
  defaults: ReviewConfig;
  providerDefaults: ReviewConfig;
  repositories: { id: number; name: string; overrides: ConfigOverrides }[];
  connections: Connection[];
  models: Record<string, { models: string[]; efforts: string[] }>;
  catalog:
    | {
        provider: string;
        models: string[];
        efforts: string[];
        updated: number;
        refreshing: boolean;
        message: string;
        failed: boolean;
      }[]
    | null;
  administrators: User[];
  accountLinked: boolean;
  accountMessage: string;
  accountWarning?: string;
  installed: boolean;
  installationMessage: string;
  ready: boolean;
  githubReviewAccount: string;
  githubMessage: string;
  providerMessage: string;
  repositoriesError: boolean;
  repositoriesIncomplete: boolean;
  githubSettingsURL: string;
  githubPermissionsURL?: string;
};
export type ReviewSummary = {
  id: string;
  execution?: string;
  number: number;
  title: string;
  repo: string;
  branch: string;
  author: string;
  state: "running" | "complete" | "interrupted" | "queued";
  findings: number | null;
  startedAt: string;
  completedAt?: string;
  duration: string;
  agents: string[];
  commit: string;
  progress: string;
  githubURL: string;
  configuration: string;
};
export type ReviewAgent = {
  id: string;
  label: string;
  provider: string;
  model: string;
  reasoning: string;
  state: string;
  duration: string;
  message: string;
};
export type Finding = {
  id: string;
  priority: string;
  title: string;
  file: string;
  line: number;
  body: string;
  sources: { label: string; provider: string; body: string }[];
};
export type ReviewDetailData = {
  review: ReviewSummary;
  agents: ReviewAgent[];
  findings: Finding[];
  message: string;
};
export type ReviewList = {
  reviews: ReviewSummary[];
  nextCursor: string;
  message: string;
  activeIncomplete?: boolean;
  githubReviewAccount?: string;
};
export type PullRequest = {
  number: number;
  title: string;
  repo: string;
  author: string;
  head: string;
};
export type ConnectionFlow = {
  ElapsedSeconds: number;
  Provider: string;
  Name: string;
  Attempt: string;
  State: string;
  Message: string;
  Code: string;
  URL: string;
  Refresh: boolean;
  Response: boolean;
  Connected: boolean;
  Start: boolean;
  Resume: boolean;
  Disconnect: boolean;
  Account?: { email?: string; id?: string; plan?: string };
  AccountNote: string;
};

export class APIError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
    public githubReviewAccount?: string,
  ) {
    super(message);
  }
}
export async function request<T>(
  path: string,
  fields?: Record<string, string>,
  signal?: AbortSignal,
): Promise<T> {
  const response = await fetch(path, {
    method: fields ? "POST" : "GET",
    credentials: "same-origin",
    cache: "no-store",
    headers: fields
      ? {
          "Content-Type": "application/x-www-form-urlencoded",
          Accept: "application/json",
        }
      : { Accept: "application/json" },
    body: fields ? new URLSearchParams(fields) : undefined,
    signal,
  });
  if (!response.headers.get("Content-Type")?.includes("application/json"))
    throw new APIError(
      response.status,
      "unexpected_response",
      response.status === 401
        ? "Your sign-in has expired. Reload this page to sign in again."
        : `The server returned an unexpected response (${response.status}). Reload or retry shortly.`,
    );
  let data;
  try {
    data = await response.json();
  } catch {
    throw new APIError(
      response.status,
      "invalid_response",
      "The server response was incomplete. No result has been assumed; reload current status before retrying.",
    );
  }
  if (!response.ok)
    throw new APIError(
      response.status,
      data.error || "request_failed",
      data.message || `The request failed (${response.status}).`,
      typeof data.githubReviewAccount === "string"
        ? data.githubReviewAccount
        : undefined,
    );
  return data as T;
}
// How long the dashboard waits for a resuming history store before offering
// a retry.
export const REVIEW_HISTORY_DEADLINE = 60000;
// The wait for a resuming store reached that deadline.
export class ReviewHistoryTimeout extends APIError {}
export const reviewHistoryTimeout = () =>
  new ReviewHistoryTimeout(
    503,
    "review_history_unavailable",
    "Your reviews are taking longer to load. Please try again.",
  );
// A paused history store is an expected loading state. Only that explicit
// response is retried; permission, query and other failures remain errors.
// One deadline bounds every attempt and wait, including a stalled request.
export async function requestReviewHistory<T>(
  path: string,
  signal?: AbortSignal,
  onResuming?: () => void,
): Promise<T> {
  const controller = new AbortController();
  const cancel = () => controller.abort(signal?.reason);
  const deadline = setTimeout(
    () => controller.abort(reviewHistoryTimeout()),
    REVIEW_HISTORY_DEADLINE,
  );
  if (signal?.aborted) cancel();
  else signal?.addEventListener("abort", cancel, { once: true });
  try {
    for (;;) {
      try {
        return await request<T>(path, undefined, controller.signal);
      } catch (error) {
        if (controller.signal.aborted) throw controller.signal.reason;
        if (
          !(error instanceof APIError) ||
          error.code !== "review_history_loading"
        )
          throw error;
        onResuming?.();
      }
      await new Promise<void>((resolve, reject) => {
        const stop = () => {
          clearTimeout(timer);
          reject(controller.signal.reason);
        };
        const timer = setTimeout(() => {
          controller.signal.removeEventListener("abort", stop);
          resolve();
        }, 5000);
        controller.signal.addEventListener("abort", stop, { once: true });
      });
    }
  } finally {
    clearTimeout(deadline);
    signal?.removeEventListener("abort", cancel);
  }
}

export function providerKey(name: string): string {
  const keys: Record<string, string> = {
    Codex: "codex",
    Claude: "claude",
    Antigravity: "antigravity",
    Grok: "grok",
    Muse: "muse",
  };
  if (!keys[name]) throw new Error("Unknown provider in workspace response.");
  return keys[name];
}
export function relativeTime(value: string): string {
  const time = Date.parse(value);
  if (!Number.isFinite(time)) return "Time unavailable";
  const minutes = Math.floor((Date.now() - time) / 60000);
  if (minutes < 1) return "Just now";
  if (minutes < 60) return `${minutes} minute${minutes === 1 ? "" : "s"} ago`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours} hour${hours === 1 ? "" : "s"} ago`;
  const days = Math.floor(hours / 24);
  if (days === 1) return "Yesterday";
  return `${days} days ago`;
}
