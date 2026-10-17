export type AWSSSO = { portal: string; accountId: string };

export function parseAWSSSO(portal: string, accountId: string): AWSSSO {
  const value = portal.trim();
  const invalidPortal = () =>
    new Error(
      "Enter your AWS-hosted access portal URL, such as https://your-company.awsapps.com/start.",
    );
  if (value.length > 2048 || /[\s\\\u0000-\u001f\u007f]/.test(value))
    throw invalidPortal();
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    throw invalidPortal();
  }
  const classic = /^[a-z\d](?:[a-z\d-]{0,61}[a-z\d])?\.awsapps\.com$/.test(
    url.hostname,
  );
  // Region pattern is the AWS SDK commercial `aws` partition regionRegex, so
  // cn-, us-gov-, us-iso*-, eu-isoe- and eusc- partition portals fail.
  const regional =
    /^ssoins-[a-z\d]{16}\.portal\.(?:us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+\.app\.aws$/.test(
      url.hostname,
    ) ||
    /^ssoins-[a-z\d]{16}\.(?:us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+\.portal\.amazonaws\.com$/.test(
      url.hostname,
    );
  if (
    url.protocol !== "https:" ||
    url.username ||
    url.password ||
    url.port ||
    (!classic && !regional) ||
    !(classic ? ["/", "/start", "/start/"] : ["/"]).includes(url.pathname)
  )
    throw invalidPortal();
  const account = accountId.trim();
  if (!/^\d{12}$/.test(account))
    throw new Error("Enter the 12-digit AWS account ID to install into.");
  // Discard portal navigation/login state; MAR supplies its own destination.
  return {
    portal: `${url.origin}${classic ? "/start/" : "/"}`,
    accountId: account,
  };
}

export function awsSSOConsoleURL(sso: AWSSSO, destination: string): string {
  const url = new URL(sso.portal);
  url.hash = `/console?${new URLSearchParams({
    account_id: sso.accountId,
    destination,
  })}`;
  return url.href;
}
