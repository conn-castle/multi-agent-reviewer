"use client";

import { Show } from "@clerk/nextjs";
import { usePathname } from "next/navigation";
import { useEffect, useRef, useState } from "react";

function AccountLinks() {
  return (
    <>
      <Show when="signed-out">
        <a className="nav-account" href="/sign-in">
          Sign in
        </a>
      </Show>
      <Show when="signed-in">
        <a className="nav-account" href="/account">
          Account
        </a>
      </Show>
    </>
  );
}

export default function Header({
  authenticationReady,
}: {
  authenticationReady: boolean;
}) {
  const pathname = usePathname();
  const isAuthRoute =
    pathname?.startsWith("/sign-in") || pathname?.startsWith("/sign-up");
  const [open, setOpen] = useState(false);
  const toggle = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!open) return;
    const media = window.matchMedia("(max-width: 860px)");
    if (!media.matches) {
      setOpen(false);
      return;
    }
    const previous = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    function onKey(event: KeyboardEvent) {
      if (event.key === "Escape") {
        setOpen(false);
        toggle.current?.focus();
      }
    }
    function onMediaChange(event: MediaQueryListEvent) {
      if (!event.matches) setOpen(false);
    }
    document.addEventListener("keydown", onKey);
    media.addEventListener("change", onMediaChange);
    return () => {
      document.body.style.overflow = previous;
      document.removeEventListener("keydown", onKey);
      media.removeEventListener("change", onMediaChange);
    };
  }, [open]);
  return (
    <>
      {open && (
        <div
          className="nav-backdrop"
          aria-hidden="true"
          onClick={() => setOpen(false)}
        />
      )}
      <header className={open ? "menu-open" : undefined}>
        <a className="brand" href="/" aria-label="Multi-Agent Reviewer — home">
          <img src="/logo.svg" alt="" />
          <span className="wordmark">
            <span>multi-agent</span>
            <span>reviewer</span>
          </span>
        </a>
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
            strokeLinecap="round"
          >
            {open ? (
              <path d="M6 6 18 18M18 6 6 18" />
            ) : (
              <path d="M4 7h16M4 12h16M4 17h16" />
            )}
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
            href="/docs"
            aria-current={pathname?.startsWith("/docs") ? "page" : undefined}
          >
            Docs
          </a>
          <a
            href="https://github.com/conn-castle/multi-agent-reviewer"
            target="_blank"
            className="github-link"
            aria-label="Multi-Agent Reviewer on GitHub"
            title="View source on GitHub"
            rel="noopener noreferrer"
          >
            <img src="/github.svg" alt="" aria-hidden="true" />
            <span>
              GitHub <span aria-hidden="true">↗</span>
            </span>
          </a>
          {!isAuthRoute && (
            <div className="nav-actions">
              {authenticationReady ? (
                <AccountLinks />
              ) : (
                <a className="nav-account" href="/sign-in">
                  Sign in
                </a>
              )}
              <a className="nav-cta" href="/get-started">
                Install MAR <span aria-hidden="true">→</span>
              </a>
            </div>
          )}
        </nav>
      </header>
    </>
  );
}
