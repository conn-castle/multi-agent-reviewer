import type { Metadata } from "next";
import type { ReactNode } from "react";
import MarketingAnalytics from "../components/MarketingAnalytics";
import SiteFrame from "../components/SiteFrame";
import "./globals.css";

const description =
  "Independent PR reviews using your existing AI subscriptions, brought together in GitHub. Runs in your AWS account.";

export const metadata: Metadata = {
  metadataBase: new URL("https://multiagentreviewer.com"),
  title: {
    default: "Multi-Agent Reviewer",
    template: "%s · Multi-Agent Reviewer",
  },
  description,
  icons: {
    icon: [
      { url: "/favicon.ico", sizes: "any" },
      { url: "/logo.svg", type: "image/svg+xml" },
    ],
    apple: "/apple-touch-icon.png",
  },
  openGraph: {
    type: "website",
    siteName: "Multi-Agent Reviewer",
    title: "Multi-Agent Reviewer",
    description,
    url: "/",
    images: [
      {
        url: "/og-image.png",
        width: 1200,
        height: 630,
        alt: "Multi-Agent Reviewer",
      },
    ],
  },
  twitter: {
    card: "summary_large_image",
    title: "Multi-Agent Reviewer",
    description,
    images: ["/og-image.png"],
  },
};

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en">
      <body>
        <SiteFrame>{children}</SiteFrame>
        <MarketingAnalytics />
      </body>
    </html>
  );
}
