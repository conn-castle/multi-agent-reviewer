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

export default async function proxy(
  request: NextRequest,
  event: NextFetchEvent,
) {
  const comingSoon = process.env.MAR_WEBSITE_COMING_SOON !== "false";
  const pathname = request.nextUrl.pathname;
  const apiRequest = pathname.startsWith("/api/");
  const machineRequest =
    pathname === "/api/releases" ||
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
      const url = new URL(
        request.nextUrl.pathname + request.nextUrl.search,
        `${request.nextUrl.protocol}//${request.headers.get("host") ?? request.nextUrl.host}`,
      );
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
  ],
};
