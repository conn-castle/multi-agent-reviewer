import {
  checkGitHubCredentials,
  CredentialReadinessError,
  provisionGitHubCredentials,
} from "../lib/github-credential-readiness.ts";

// A process deadline also bounds stdin and AWS credential-provider resolution.
const deadline = setTimeout(() => {
  console.error(
    JSON.stringify({
      status: "blocked",
      code: "deadline",
      message:
        "Credential verification exceeded 60 seconds. Check stdin/provider/service availability and retry; an interrupted provisioning write may have persisted and must be verified.",
    }),
  );
  process.exit(1);
}, 60000);
async function stdinSecret() {
  if (process.stdin.isTTY)
    throw new CredentialReadinessError(
      "stdin_required",
      "Pipe the credential from a protected secret source to stdin; interactive terminal input and secret arguments are not accepted.",
    );
  let input = "";
  for await (const chunk of process.stdin) {
    input += chunk.toString("utf8");
    if (Buffer.byteLength(input) > 128)
      throw new CredentialReadinessError(
        "stdin_invalid",
        "Expected one OAuth client secret through stdin only.",
      );
  }
  return input.replace(/\r?\n$/, "");
}
try {
  const [mode, ...extra] = process.argv.slice(2);
  if (extra.length || !["check", "provision"].includes(mode))
    throw new CredentialReadinessError(
      "usage",
      "Usage: github-credentials.ts check|provision. Provision accepts a credential through stdin only; no flags or secret arguments.",
    );
  const result =
    mode === "check"
      ? await checkGitHubCredentials()
      : await provisionGitHubCredentials(await stdinSecret());
  console.log(JSON.stringify(result));
} catch (error) {
  const safe =
    error instanceof CredentialReadinessError
      ? error
      : new CredentialReadinessError(
          "verification_failed",
          "Credential verification failed. Check input and configured AWS/provider availability and retry; deployment remains blocked.",
        );
  console.error(
    JSON.stringify({
      status: "blocked",
      code: safe.code,
      message: safe.message,
      retryAfter: safe.retryAfter,
      errorType: safe.errorType,
      requestId: safe.requestId,
    }),
  );
  process.exitCode = 1;
} finally {
  clearTimeout(deadline);
  process.stdin.destroy();
}
