import { AccountError } from "./account.ts";
import {
  awsRegions,
  type InstallationSelection,
} from "./installation-selection.ts";

// Relay only this fixed STS action to the selected regional AWS endpoint.
// AWS verifies SigV4, including the installation/release/proof-hash header.
// No caller URL, secret access key or general AWS credential is accepted.
export async function verifySetupAWSIdentity(
  value: unknown,
  selection: InstallationSelection,
  binding: string,
  now: number,
  transport: typeof fetch = fetch,
) {
  const reject = (): never => {
    throw new AccountError(
      403,
      "connection_aws_identity",
      "AWS could not verify this setup in the selected account. Keep the existing installation and retry from its AWS workflow.",
    );
  };
  if (!value || typeof value !== "object" || Array.isArray(value)) reject();
  const headers = value as Record<string, unknown>;
  const allowed = [
    "authorization",
    "x-amz-date",
    "x-amz-security-token",
    "x-mar-installation",
  ];
  if (
    Object.keys(headers).some((key) => !allowed.includes(key)) ||
    Object.values(headers).some(
      (v) =>
        typeof v !== "string" || v.length > 8192 || /[\r\n]/.test(v as string),
    )
  )
    reject();
  const date = headers["x-amz-date"] as string;
  if (
    typeof date !== "string" ||
    !/^\d{8}T\d{6}Z$/.test(date) ||
    headers["x-mar-installation"] !== binding
  )
    reject();
  const stamp = Date.parse(
    `${date.slice(0, 4)}-${date.slice(4, 6)}-${date.slice(6, 8)}T${date.slice(9, 11)}:${date.slice(11, 13)}:${date.slice(13, 15)}Z`,
  );
  if (!Number.isFinite(stamp) || Math.abs(now - stamp) > 120_000) reject();
  const auth =
    typeof headers.authorization === "string" ? headers.authorization : "";
  const signature = auth.match(
    /^AWS4-HMAC-SHA256 Credential=([A-Z0-9]{16,128})\/(\d{8})\/([a-z0-9-]+)\/sts\/aws4_request, SignedHeaders=([a-z;-]+), Signature=([a-f0-9]{64})$/,
  );
  const signed = [
    "host",
    "x-amz-date",
    ...(headers["x-amz-security-token"] ? ["x-amz-security-token"] : []),
    "x-mar-installation",
  ]
    .sort()
    .join(";");
  if (
    !signature ||
    signature[2] !== date.slice(0, 8) ||
    signature[3] !== selection.region ||
    signature[4] !== signed ||
    !awsRegions.includes(selection.region)
  )
    reject();
  let response: Response;
  try {
    response = await transport(
      `https://sts.${selection.region}.amazonaws.com/?Action=GetCallerIdentity&Version=2011-06-15`,
      {
        method: "GET",
        headers: headers as Record<string, string>,
        redirect: "error",
        signal: AbortSignal.timeout(5000),
      },
    );
  } catch {
    throw new AccountError(
      503,
      "connection_aws_unavailable",
      "AWS identity verification is temporarily unavailable. The existing installation is retained; retry its workflow.",
    );
  }
  const unavailable = (): never => {
    throw new AccountError(
      503,
      "connection_aws_unavailable",
      "AWS identity verification is temporarily unavailable. The existing installation is retained; retry its workflow.",
    );
  };
  if (response.status >= 500 || response.status === 429) unavailable();
  const reader = response.body?.getReader();
  if (!reader) reject();
  // One streaming decoder keeps a multi-byte character split across chunks.
  const decoder = new TextDecoder();
  let text = "",
    length = 0;
  try {
    while (true) {
      const part = await reader!.read();
      if (part.done) {
        text += decoder.decode();
        break;
      }
      length += part.value.length;
      if (length > 8192) {
        await reader!.cancel();
        reject();
      }
      text += decoder.decode(part.value, { stream: true });
    }
  } finally {
    reader!.releaseLock();
  }
  if (!response.ok) {
    if (
      /<Code>(?:Throttling|ThrottlingException|RequestLimitExceeded)<\/Code>/.test(
        text,
      )
    )
      unavailable();
    reject();
  }
  // STS's Account result is a numeric element; no external XML entities or
  // arbitrary response content are interpreted or exposed to the caller.
  const accounts = [...text.matchAll(/<Account>(\d{12})<\/Account>/g)];
  if (accounts.length !== 1 || accounts[0][1] !== selection.awsAccountId)
    reject();
  const arns = [...text.matchAll(/<Arn>([^<]+)<\/Arn>/g)];
  const issuer = new RegExp(
    `^arn:aws:sts::${selection.awsAccountId}:assumed-role/(?:MultiAgentReviewerInstallerControl|MultiAgentReviewerInstallation)/[A-Za-z0-9+=,.@_-]{2,64}$`,
  );
  if (arns.length !== 1 || !issuer.test(arns[0][1])) reject();
}
