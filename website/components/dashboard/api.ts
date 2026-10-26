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
  combine: Stage;
  followups: number;
};
export type ConfigOverrides = Partial<ReviewConfig>;
export type User = { id: number; login: string; type: string };
export type Connection = {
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
  installed: boolean;
  installationMessage: string;
  ready: boolean;
  githubMessage: string;
  providerMessage: string;
  repositoriesError: boolean;
  repositoriesIncomplete: boolean;
  githubSettingsURL: string;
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
};
export type PullRequest = {
  number: number;
  title: string;
  repo: string;
  author: string;
  head: string;
};
export type ConnectionFlow = {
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
    );
  return data as T;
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
