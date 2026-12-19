import type { AcquisitionAttribution } from "./marketing-analytics.ts";

export type AccountUse = "commercial" | "noncommercial";
export type GitHubAccount = {
  id: number;
  login: string;
  name: string | null;
  email: string | null;
};
export type AccountRecord = {
  id: string;
  owner: string;
  revision: number;
  createdAt: string;
};
export type AccountWorkspace = {
  account: AccountRecord;
  github: GitHubAccount[];
};
export class AccountError extends Error {
  readonly status: number;
  readonly code: string;
  readonly retryAfter?: number;
  constructor(
    status: number,
    code: string,
    message: string,
    retryAfter?: number,
  ) {
    super(message);
    this.name = "AccountError";
    this.status = status;
    this.code = code;
    this.retryAfter = retryAfter;
  }
}
export function accountConflict(): never {
  throw new AccountError(
    409,
    "account_changed",
    "This account changed in another tab. Refresh its saved settings before trying again.",
  );
}
export type AccountStore = {
  workspace(owner: string): Promise<AccountWorkspace>;
  add(account: AccountRecord, profile: GitHubAccount): Promise<void>;
  remove(account: AccountRecord, id: number): Promise<void>;
  limitLookup(owner: string): Promise<void>;
  deleteAccount?(
    account: AccountRecord,
    beforeDelete?: () => Promise<void>,
    now?: number,
  ): Promise<void>;
  saveAcquisition?(
    accountId: string,
    attribution: AcquisitionAttribution,
  ): Promise<void>;
  getAcquisition?(accountId: string): Promise<AcquisitionAttribution | null>;
};
