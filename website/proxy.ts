import {
  NextResponse,
  type NextRequest,
  type NextFetchEvent,
} from "next/server";
import { authenticationConfigured } from "./lib/auth";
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
    pathname === "/api/installation-links" ||
    /^\/api\/installation-links\/[^/]+\/claim$/.test(pathname) ||
    pathname.startsWith("/api/installation-downloads/") ||
    pathname === "/api/license" ||
    pathname === "/api/license/trial-start";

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
    pathname === "/connect" ||
    pathname === "/api/connect" ||
    pathname.startsWith("/api/connect/") ||
    pathname === "/sign-in" ||
    pathname.startsWith("/sign-in/") ||
    pathname === "/sign-up" ||
    pathname.startsWith("/sign-up/");
  const authenticationReady = authRoute && (await authenticationConfigured());
  // Clerk captures its environment at import time. Load the key first.
  const response =
    (authRoute && authenticationReady
      ? await (await import("@clerk/nextjs/server")).clerkMiddleware()(
          request,
          event,
        )
      : undefined) ?? NextResponse.next();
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
