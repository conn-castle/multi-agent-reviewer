const exactMarketingPaths = new Set(["/", "/contact", "/privacy", "/terms"]);
const marketingPrefixes = ["/lp", "/docs"];
const referrerPairs = [
  ["$referrer", "$referring_domain"],
  ["$initial_referrer", "$initial_referring_domain"],
  ["$session_entry_referrer", "$session_entry_referring_domain"],
] as const;

export const posthogToken = "phc_BHtwwAqkFjpvoWoJ2KwLTeRK9W9k5SWLw8ENhUZW2web";
const maxCookieLength = 3072;
const queryKeys = [
  "utm_source",
  "utm_medium",
  "utm_campaign",
  "utm_term",
  "utm_content",
  "gclid",
  "wbraid",
  "gbraid",
  "fbclid",
  "twclid",
  "rdt_cid",
] as const;
export type AcquisitionAttribution = Partial<
  Record<
    (typeof queryKeys)[number] | "landing_path" | "initial_referrer",
    string
  >
>;

function clean(value: unknown, origin: string) {
  if (typeof value !== "string") return "";
  const text = value
    .replace(/[\x00-\x1f\x7f]+/g, "")
    .trim()
    .slice(0, 200);
  const sensitive = (v: string) =>
    /\S+@\S+\.\S+/.test(v) ||
    /\/connect\?|redirect_url=/i.test(v) ||
    /(?:gh[pousr]_|github_pat_|(?:sk|rk)_(?:live|test)_|whsec_)[a-z0-9_.-]{6,}/i.test(
      v,
    ) ||
    (v.startsWith("/") && !isAllowlistedMarketingPath(v.split(/[?#]/, 1)[0])) ||
    (/^https?:/i.test(v) && isSensitiveSameOriginUrl(v, origin));
  if (sensitive(text)) return "";
  if (!/%[\da-f]{2}/i.test(text)) return text;
  try {
    return sensitive(decodeURIComponent(text)) ? "" : text;
  } catch {
    return "";
  }
}

function externalReferrer(value: unknown, origin: string) {
  if (typeof value !== "string" || !value) return "";
  try {
    const url = new URL(value);
    if (
      !["https:", "http:"].includes(url.protocol) ||
      url.origin === origin ||
      /^(www\.)?multiagentreviewer\.com$/.test(url.hostname) ||
      url.origin.length > 200
    )
      return "";
    return url.origin;
  } catch {
    return "";
  }
}

export function sanitizeAcquisition(
  input: unknown,
  origin = "https://multiagentreviewer.com",
): AcquisitionAttribution | null {
  if (!input || typeof input !== "object" || Array.isArray(input)) return null;
  const field = (key: string) =>
    Object.hasOwn(input, key)
      ? (input as Record<string, unknown>)[key]
      : undefined;
  const out: AcquisitionAttribution = {};
  for (const k of queryKeys) {
    const v = clean(field(k), origin);
    if (v) out[k] = v;
  }
  const path = clean(field("landing_path"), origin);
  if (path && !/[?#]|\.\./.test(path) && isAllowlistedMarketingPath(path))
    out.landing_path = path;
  const ref = externalReferrer(field("initial_referrer"), origin);
  if (ref) out.initial_referrer = ref;
  return Object.keys(out).length ? out : null;
}

export function parseAcquisitionCookie(
  cookieHeader?: string | null,
  origin?: string,
): AcquisitionAttribution | null {
  const raw = cookieHeader?.match(/(?:^|;)\s*mar_acq=([^;]*)/)?.[1].trimEnd();
  if (!raw || raw.length > maxCookieLength) return null;
  try {
    return sanitizeAcquisition(JSON.parse(decodeURIComponent(raw)), origin);
  } catch {
    return null;
  }
}

export function captureFirstTouchCookie(
  urlStr: string,
  referrer?: string | null,
  cookieHeader?: string | null,
): string | null {
  let u: URL;
  try {
    u = new URL(urlStr);
  } catch {
    return null;
  }
  if (
    !isAllowlistedMarketingPath(u.pathname) ||
    parseAcquisitionCookie(cookieHeader, u.origin)
  )
    return null;
  const attr = sanitizeAcquisition(
    {
      ...Object.fromEntries(queryKeys.map((k) => [k, u.searchParams.get(k)])),
      landing_path: u.pathname,
      initial_referrer: referrer,
    },
    u.origin,
  );
  if (!attr) return null;
  const encoded = encodeURIComponent(JSON.stringify(attr));
  return encoded.length <= maxCookieLength
    ? `mar_acq=${encoded}; Path=/; SameSite=Lax; Max-Age=2592000${u.protocol === "https:" ? "; Secure" : ""}`
    : null;
}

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
