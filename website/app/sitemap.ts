import type { MetadataRoute } from "next";

const baseURL = "https://multiagentreviewer.com";

const publicRoutes = [
  "/",
  "/docs",
  "/docs/aws-setup",
  "/docs/install",
  "/docs/aws-installation-link",
  "/docs/reviews",
  "/docs/manage",
  "/docs/troubleshooting",
  "/contact",
  "/privacy",
  "/terms",
] as const;

export default function sitemap(): MetadataRoute.Sitemap {
  return publicRoutes.map((route) => ({
    url: `${baseURL}${route}`,
  }));
}
