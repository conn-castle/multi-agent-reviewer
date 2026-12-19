"use client";

import { usePathname } from "next/navigation";
import { useEffect } from "react";
import {
  captureFirstTouchCookie,
  isAllowlistedMarketingPath,
  isSensitiveSameOriginUrl,
  posthogToken,
  sanitizeReferrerProperties,
} from "../lib/marketing-analytics";

let initialized = false;

function isMarketingDocument() {
  return (
    isAllowlistedMarketingPath(window.location.pathname) &&
    !document.querySelector("[data-not-found]")
  );
}

export default function MarketingAnalytics() {
  const pathname = usePathname();

  useEffect(() => {
    if (
      process.env.NEXT_PUBLIC_MAR_ANALYTICS_ENABLED !== "true" ||
      !isAllowlistedMarketingPath(pathname) ||
      !isMarketingDocument()
    ) {
      return;
    }

    const cookie = captureFirstTouchCookie(
      window.location.href,
      document.referrer,
      document.cookie,
    );
    if (cookie) document.cookie = cookie;

    if (initialized) return;

    import("posthog-js")
      .then(({ default: posthog }) => {
        // Strict Mode can run the effect twice, and the page may change during import.
        if (initialized || !isMarketingDocument()) return;
        const origin = window.location.origin;
        const sensitiveReferrer = isSensitiveSameOriginUrl(
          document.referrer,
          origin,
        );
        posthog.init(posthogToken, {
          api_host: "/lantern",
          ui_host: "https://us.posthog.com",
          defaults: "2026-08-30",
          person_profiles: "identified_only",
          autocapture: true,
          capture_pageleave: true,
          capture_heatmaps: true,
          capture_performance: { web_vitals: true },
          disable_session_recording: true,
          disable_surveys: true,
          capture_dead_clicks: false,
          capture_exceptions: false,
          advanced_disable_flags: true,
          save_referrer: !sensitiveReferrer,
          save_campaign_params: !sensitiveReferrer,
          before_send: (event) => {
            if (typeof window !== "undefined") {
              if (!isMarketingDocument()) return null;
              const currentOrigin = window.location.origin;
              sanitizeReferrerProperties(event.properties, currentOrigin);
              sanitizeReferrerProperties(event.$set, currentOrigin);
              sanitizeReferrerProperties(event.$set_once, currentOrigin);
              sanitizeReferrerProperties(
                event.properties?.$set_once as
                  Record<string, unknown> | undefined,
                currentOrigin,
              );
            }
            return event;
          },
          loaded(ph) {
            const url = new URL(window.location.href);
            if (url.searchParams.get("owner") !== "1") return;
            ph.setInternalOrTestUser();
            ph.register({ is_owner: true });
            url.searchParams.delete("owner");
            window.history.replaceState(window.history.state, "", url);
          },
        });
        initialized = true;
      })
      .catch((error) =>
        console.error("Marketing analytics failed to initialize", error),
      );
  }, [pathname]);

  return null;
}
