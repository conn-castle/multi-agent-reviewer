"use client";

import { Show } from "@clerk/nextjs";
import { useEffect, useRef, useState } from "react";

function AccountLinks() {
  return (
    <>
      <Show when="signed-out">
        <a href="/sign-in">Sign in</a>
      </Show>
      <Show when="signed-in">
        <a href="/account">Account</a>
      </Show>
    </>
  );
}

export default function Header({
  authenticationReady,
  installation = false,
}: {
  authenticationReady: boolean;
  installation?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const toggle = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    function onKey(event: KeyboardEvent) {
      if (event.key === "Escape" && open) {
        setOpen(false);
        toggle.current?.focus();
      }
    }
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [open]);
  return (
    <header>
      <a className="brand" href="/" aria-label="Multi-Agent Reviewer — home">
        <img src="/logo.svg" alt="" />
        <span className="wordmark">
          <span>multi-agent</span>
          <span>reviewer</span>
        </span>
      </a>
      {installation ? (
        <span className="installation-location">MAR website</span>
      ) : (
        <>
          <button
            ref={toggle}
            className="menu-toggle"
            type="button"
            aria-label={open ? "Close menu" : "Open menu"}
            aria-expanded={open}
            aria-controls="main-nav"
            onClick={() => setOpen(!open)}
          >
            <svg
              viewBox="0 0 24 24"
              aria-hidden="true"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
            >
              <path d="M4 7h16M4 12h16M4 17h16" />
            </svg>
          </button>
          <nav
            id="main-nav"
            className="nav-menu"
            aria-label="Main navigation"
            data-open={String(open)}
            onClick={() => setOpen(false)}
          >
            <a href="/#how-it-works">How it works</a>
            <a href="/#pricing">Pricing</a>
            <a
              href="https://github.com/conn-castle/multi-agent-reviewer"
              target="_blank"
              className="github-link"
              aria-label="Multi-Agent Reviewer on GitHub"
              title="View source on GitHub"
              rel="noopener noreferrer"
            >
              <img src="/github.svg" alt="" aria-hidden="true" />
            </a>
            {authenticationReady ? (
              <AccountLinks />
            ) : (
              <a href="/sign-in">Sign in</a>
            )}
            <a className="nav-cta" href="/get-started">
              Install MAR ↗
            </a>
          </nav>
        </>
      )}
    </header>
  );
}
