// Shared by server routes and client components: keep this free of Node imports.
export const githubUsernamePattern = /^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i;
const uuidV4Pattern =
  /^[a-f\d]{8}-[a-f\d]{4}-4[a-f\d]{3}-[89ab][a-f\d]{3}-[a-f\d]{12}$/i;

export const isGitHubUsername = (value: unknown): value is string =>
  typeof value === "string" &&
  githubUsernamePattern.test(value) &&
  !value.includes("--");

export const isUUIDv4 = (value: unknown): value is string =>
  typeof value === "string" && uuidV4Pattern.test(value);
