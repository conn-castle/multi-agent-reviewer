const exactMarketingPaths = new Set(["/", "/contact", "/privacy", "/terms"]);
const marketingPrefixes = ["/lp", "/docs"];
const referrerPairs = [
  ["$referrer", "$referring_domain"],
  ["$initial_referrer", "$initial_referring_domain"],
  ["$session_entry_referrer", "$session_entry_referring_domain"],
] as const;

export function isAllowlistedMarketingPath(pathname: string): boolean {
  if (exactMarketingPaths.has(pathname)) return true;
  return marketingPrefixes.some(
    (prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`),
  );
}

export function isSensitiveSameOriginUrl(
  value: unknown,
  origin: string,
): boolean {
  if (typeof value !== "string") return false;
  try {
    const url = new URL(value);
    return url.origin === origin && !isAllowlistedMarketingPath(url.pathname);
  } catch {
    return false;
  }
}

export function sanitizeReferrerProperties(
  record: Record<string, unknown> | undefined,
  origin: string,
): void {
  if (!record) return;
  for (const [referrerKey, domainKey] of referrerPairs) {
    if (isSensitiveSameOriginUrl(record[referrerKey], origin)) {
      record[referrerKey] = "$direct";
      if (domainKey in record) record[domainKey] = "$direct";
    }
  }
}
