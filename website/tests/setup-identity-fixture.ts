// Synthetic signatures and a controlled authoritative STS boundary. No AWS
// credential or network call is used by the website tests.
export function setupIdentity(
  installation: string,
  release: string,
  digest: string,
  now: number,
  region = "us-east-1",
) {
  const date = new Date(now).toISOString().replace(/[-:]|\.\d{3}/g, "");
  return {
    authorization: `AWS4-HMAC-SHA256 Credential=ASIAEXAMPLE0000000000/${date.slice(0, 8)}/${region}/sts/aws4_request, SignedHeaders=host;x-amz-date;x-amz-security-token;x-mar-installation, Signature=${"a".repeat(64)}`,
    "x-amz-date": date,
    "x-amz-security-token": "synthetic-session-token",
    "x-mar-installation": `${installation}:${release}:${digest}`,
  };
}
export const setupSTS = (account = "123456789012") =>
  (async () =>
    new Response(
      `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>${account}</Account><Arn>arn:aws:sts::${account}:assumed-role/MultiAgentReviewerInstallerControl/test-session</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>`,
    )) as typeof fetch;
