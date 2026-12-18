import {
  NextResponse,
  type NextRequest,
  type NextFetchEvent,
} from "next/server";
import {
  authenticationConfigured,
  authenticationDecisionHeader,
} from "./lib/auth";
import { comingSoonHtml } from "./lib/coming-soon";

const previewHeaders = {
  "Cache-Control": "private, no-store",
  "X-Robots-Tag": "noindex, nofollow",
};
const lanternStrippedHeaders = [
  "cookie",
  "authorization",
  "proxy-authorization",
  "referer",
  authenticationDecisionHeader,
];
const lanternAllowedPath =
  /^\/lantern\/(?:(?:e|s|batch|capture|decide|flags)(?:\/|$)|i\/|static\/|array\/)/;

const loopbackHosts = new Set(["localhost", "127.0.0.1", "[::1]"]);
const canonicalHosts = new Set([
  "multiagentreviewer.com",
  "www.multiagentreviewer.com",
]);
const amplifyHostPattern =
  /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+amplifyapp\.com$/;

function isTrustedPreviewHost(parsed: URL, request: NextRequest): boolean {
  if (parsed.host === request.nextUrl.host.toLowerCase()) return true;
  if (loopbackHosts.has(parsed.hostname)) return true;
  if (
    !parsed.port &&
    (canonicalHosts.has(parsed.hostname) ||
      amplifyHostPattern.test(parsed.hostname))
  ) {
    return true;
  }
  const devHost = process.env.MAR_WEBSITE_DEV_HOST?.trim().toLowerCase();
  if (
    process.env.NODE_ENV === "development" &&
    devHost &&
    loopbackHosts.has(request.nextUrl.hostname) &&
    parsed.hostname === devHost
  ) {
    return true;
  }
  return false;
}

function safeRedirectURL(request: NextRequest): URL {
  const fallbackOrigin = request.nextUrl.origin;
  const protocol = request.nextUrl.protocol === "https:" ? "https:" : "http:";
  const rawHost = request.headers.get("host");
  let baseOrigin = fallbackOrigin;
  if (rawHost) {
    try {
      const parsed = new URL(`${protocol}//${rawHost}`);
      if (
        !parsed.username &&
        !parsed.password &&
        parsed.pathname === "/" &&
        !parsed.search &&
        !parsed.hash &&
        parsed.host === rawHost.toLowerCase() &&
        isTrustedPreviewHost(parsed, request)
      ) {
        baseOrigin = parsed.origin;
      }
    } catch {
      baseOrigin = fallbackOrigin;
    }
  }
  const rawPath = request.nextUrl.pathname;
  const safePath = /^[/\\]{2,}|\\/.test(rawPath)
    ? "/" + rawPath.replace(/^[/\\]+/, "").replaceAll("\\", "/")
    : rawPath || "/";
  const url = new URL(baseOrigin);
  url.pathname = safePath;
  url.search = request.nextUrl.search;
  if (url.origin !== baseOrigin) return new URL("/", baseOrigin);
  return url;
}

export default async function proxy(
  request: NextRequest,
  event: NextFetchEvent,
) {
  const pathname = request.nextUrl.pathname;
  // Next's external rewrites match case-insensitively.
  const lanternRequest = /^\/lantern(?:\/|$)/i.test(pathname);
  if (
    lanternRequest &&
    process.env.NEXT_PUBLIC_MAR_ANALYTICS_ENABLED !== "true"
  ) {
    return new NextResponse(null, {
      status: 404,
      headers: { "Cache-Control": "no-store" },
    });
  }

  const comingSoon = process.env.MAR_WEBSITE_COMING_SOON !== "false";
  const apiRequest = lanternRequest || pathname.startsWith("/api/");
  const machineRequest =
    pathname === "/api/releases" ||
    pathname === "/api/releases/latest" ||
    pathname === "/api/billing/webhook" ||
    pathname === "/api/installation-links" ||
    /^\/api\/installation-links\/[^/]+\/claim$/.test(pathname) ||
    pathname.startsWith("/api/installation-downloads/") ||
    pathname === "/api/license" ||
    pathname === "/api/license/trial-start" ||
    pathname === "/api/license/installation";

  if (comingSoon) {
    const flag = request.nextUrl.searchParams.get("preview");
    if (
      request.method === "GET" &&
      !apiRequest &&
      (flag === "1" || flag === "0")
    ) {
      const url = safeRedirectURL(request);
      url.searchParams.delete("preview");
      const response = NextResponse.redirect(url, {
        status: 303,
        headers: previewHeaders,
      });
      response.cookies.set("mar_preview", flag === "1" ? "1" : "", {
        path: "/",
        httpOnly: true,
        secure: request.nextUrl.protocol === "https:",
        sameSite: "lax",
        maxAge: flag === "1" ? 60 * 60 * 24 * 30 : 0,
      });
      return response;
    }

    if (!machineRequest && request.cookies.get("mar_preview")?.value !== "1") {
      return apiRequest
        ? NextResponse.json(
            { message: "The website is not available yet." },
            { status: 503, headers: previewHeaders },
          )
        : new NextResponse(comingSoonHtml, {
            headers: {
              ...previewHeaders,
              "Content-Type": "text/html; charset=utf-8",
            },
          });
    }
  }

  if (lanternRequest) {
    if (!lanternAllowedPath.test(pathname)) {
      return new NextResponse(null, {
        status: 404,
        headers: comingSoon ? previewHeaders : { "Cache-Control": "no-store" },
      });
    }
    const headers = new Headers(request.headers);
    for (const name of lanternStrippedHeaders) headers.delete(name);
    return NextResponse.next({ request: { headers } });
  }

  if (pathname.length > 1 && pathname.endsWith("/")) {
    const location =
      "/" +
      pathname
        .replace(/^[/\\]+/, "")
        .replaceAll("\\", "/")
        .replace(/\/+$/, "") +
      request.nextUrl.search;
    return new NextResponse(null, {
      status: 308,
      headers: { ...(comingSoon ? previewHeaders : {}), Location: location },
    });
  }

  const authRoute =
    pathname === "/account" ||
    pathname.startsWith("/account/") ||
    pathname === "/api/account" ||
    pathname.startsWith("/api/account/") ||
    // /install reads server auth. /docs is public, and /install/help redirects there.
    pathname === "/install" ||
    pathname === "/connect" ||
    pathname === "/api/connect" ||
    pathname.startsWith("/api/connect/") ||
    pathname === "/sign-in" ||
    pathname.startsWith("/sign-in/") ||
    pathname === "/sign-up" ||
    pathname.startsWith("/sign-up/");
  // Decide authentication once for this request and forward that decision
  // to server code. Any client-supplied value is always replaced or removed.
  const forward = (decision?: "ready" | "unavailable") => {
    const headers = new Headers(request.headers);
    headers.delete(authenticationDecisionHeader);
    if (decision) headers.set(authenticationDecisionHeader, decision);
    return NextResponse.next({ request: { headers } });
  };
  const authenticationReady = authRoute && (await authenticationConfigured());
  // Clerk captures its environment at import time. Load the key first.
  // clerkMiddleware adds its own request headers to the forwarded response.
  let response: Response = authRoute ? forward("unavailable") : forward();
  if (authenticationReady) {
    const { clerkMiddleware } = await import("@clerk/nextjs/server");
    // Without a Clerk result, server auth() stays unavailable.
    response =
      (await clerkMiddleware(() => forward("ready"))(request, event)) ??
      response;
  }
  if (authRoute) {
    response.headers.set(
      "Referrer-Policy",
      pathname === "/connect" || pathname === "/account/download-renewal"
        ? "no-referrer"
        : "strict-origin",
    );
  }
  if (comingSoon) {
    for (const [name, value] of Object.entries(previewHeaders))
      response.headers.set(name, value);
  }
  return response;
}

export const config = {
  matcher: [
    "/((?!_next/|.*\\.[^/]+$).*)",
    "/account/:path*",
    "/sign-in/:path*",
    "/sign-up/:path*",
    "/api/:path*",
    "/:lantern([lL][aA][nN][tT][eE][rR][nN])",
    "/:lantern([lL][aA][nN][tT][eE][rR][nN])/:path*",
  ],
};
