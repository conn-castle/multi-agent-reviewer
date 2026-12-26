export type InstalledGitHubAccount = {
  id: number;
  login: string;
  type: "User" | "Organization";
};
export type InstallationDetails = {
  github_account: InstalledGitHubAccount;
  dashboard_url: string;
  lifecycle_url?: string;
  installed_version?: string;
  available_version?: string;
  version_checked?: string;
};

export function isInstalledGitHubAccount(
  value: unknown,
): value is InstalledGitHubAccount {
  const account = value as Partial<InstalledGitHubAccount> | null;
  return Boolean(
    account &&
    typeof account === "object" &&
    Number.isSafeInteger(account.id) &&
    account.id! > 0 &&
    typeof account.login === "string" &&
    /^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(account.login) &&
    !account.login.includes("--") &&
    ["User", "Organization"].includes(account.type!),
  );
}

// ManagementUrl is a public Lambda origin, never a setup URL or bearer link.
export function isDashboardURL(value: unknown): value is string {
  if (typeof value !== "string" || value.length > 256) return false;
  try {
    const url = new URL(value);
    return (
      url.protocol === "https:" &&
      /^[a-z0-9]+\.lambda-url\.[a-z]+-[a-z]+-\d+\.on\.aws$/.test(
        url.hostname,
      ) &&
      !url.username &&
      !url.password &&
      !url.port &&
      url.pathname === "/" &&
      !url.search &&
      !url.hash &&
      value === url.origin + "/"
    );
  } catch {
    return false;
  }
}

// The lifecycle catalog only offers newer, non-withdrawn releases.
export function updateNotice(update?: {
  phase: string;
  available: string;
  blocker: string;
}) {
  if (!update) return "";
  if (update.phase === "checks_failed") return "MAR update needs attention";
  if (update.blocker) return "MAR update check failed";
  if (update.phase) return "MAR update in progress";
  return update.available ? `MAR ${update.available} available` : "";
}
