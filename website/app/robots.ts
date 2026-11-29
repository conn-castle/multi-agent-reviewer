import type { MetadataRoute } from "next";

export const dynamic = "force-dynamic";

export default function robots(): MetadataRoute.Robots {
  if (process.env.MAR_WEBSITE_COMING_SOON !== "false") {
    return {
      rules: {
        userAgent: "*",
        disallow: "/",
      },
    };
  }
  return {
    rules: {
      userAgent: "*",
      allow: "/",
      disallow: [
        "/account",
        "/install",
        "/get-started",
        "/connect",
        "/sign-in",
        "/sign-up",
        "/api/",
      ],
    },
    sitemap: "https://multiagentreviewer.com/sitemap.xml",
  };
}
