"use client";

import { SignOutButton } from "@clerk/nextjs";
import {
  useEffect,
  useRef,
  useState,
  type ReactNode,
  type RefObject,
} from "react";

export const views = {
  home: "Home",
  installations: "Installations",
  accounts: "Licensed accounts",
  billing: "Billing",
  account: "Account settings",
} as const;
export type View = keyof typeof views;
export function NavIcon({ view }: { view: View }) {
  return (
    <svg viewBox="0 0 24 24" aria-hidden="true">
      {view === "home" ? (
        <path d="m3 10 9-7 9 7v10H3ZM9 20v-7h6v7" />
      ) : view === "accounts" ? (
        <>
          <path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2M16 3a4 4 0 0 1 0 8M22 21v-2a4 4 0 0 0-3-3.87" />
          <circle cx="9" cy="7" r="4" />
        </>
      ) : view === "billing" ? (
        <>
          <rect x="2" y="4" width="20" height="16" rx="2" />
          <path d="M2 10h20M6 15h3" />
        </>
      ) : view === "installations" ? (
        <>
          <rect x="3" y="3" width="18" height="7" rx="2" />
          <rect x="3" y="14" width="18" height="7" rx="2" />
        </>
      ) : (
        <>
          <circle cx="12" cy="8" r="4" />
          <path d="M4 21v-3a8 8 0 0 1 16 0v3" />
        </>
      )}
    </svg>
  );
}

export default function AccountFrame({
  name,
  email,
  view,
  title,
  commercialRelevant,
  accountPage = false,
  mainRef,
  children,
}: {
  name: string;
  email: string | null;
  view: View;
  title?: string;
  commercialRelevant: boolean;
  accountPage?: boolean;
  mainRef: RefObject<HTMLElement | null>;
  children: ReactNode;
}) {
  const [profileOpen, setProfileOpen] = useState(false);
  const profileRef = useRef<HTMLDivElement>(null);
  const profileButtonRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!profileOpen) return;
    const dismissOutside = (event: Event) => {
      if (!profileRef.current?.contains(event.target as Node))
        setProfileOpen(false);
    };
    const dismissEscape = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        setProfileOpen(false);
        profileButtonRef.current?.focus();
      }
    };
    document.addEventListener("pointerdown", dismissOutside);
    document.addEventListener("focusin", dismissOutside);
    document.addEventListener("keydown", dismissEscape);
    return () => {
      document.removeEventListener("pointerdown", dismissOutside);
      document.removeEventListener("focusin", dismissOutside);
      document.removeEventListener("keydown", dismissEscape);
    };
  }, [profileOpen]);
  const initials = name
    .split(/\s+/)
    .slice(0, 2)
    .map((part) => part[0])
    .join("")
    .toUpperCase();
  return (
    <div className="account-workspace">
      <aside className="sidebar">
        <a className="brand" href="/">
          <img src="/logo.svg" width="36" height="36" alt="" />
          <span>
            multi-agent
            <br />
            reviewer
          </span>
        </a>
        <div className="workspace-identity">
          <span className="workspace-mark" aria-hidden="true">
            {initials}
          </span>
          <div>
            <strong>{name}</strong>
            <span>MAR account</span>
          </div>
        </div>
        <nav className="app-nav" aria-label="Account navigation">
          <span className="nav-label">Workspace</span>
          {(Object.keys(views) as View[])
            .filter(
              (item) =>
                commercialRelevant || !["accounts", "billing"].includes(item),
            )
            .map((item) => (
              <a
                key={item}
                href={accountPage ? `#${item}` : `/account#${item}`}
                aria-current={view === item ? "page" : undefined}
                onClick={() =>
                  accountPage && setTimeout(() => mainRef.current?.focus(), 0)
                }
              >
                <NavIcon view={item} />
                {views[item]}
              </a>
            ))}
        </nav>
        <div className="sidebar-bottom">
          <p>
            Customer-owned infrastructure<span>Reviews run in your AWS.</span>
          </p>
        </div>
      </aside>
      <div className="workspace">
        <header className="workspace-header">
          <div className="breadcrumb">
            <span>{name}</span>
            <span className="breadcrumb-separator">/</span>
            <strong>{title ?? views[view]}</strong>
          </div>
          <div className="account-session" ref={profileRef}>
            <button
              type="button"
              className="profile-trigger"
              ref={profileButtonRef}
              aria-expanded={profileOpen}
              aria-controls="account-profile"
              onClick={() => setProfileOpen(!profileOpen)}
            >
              <span className="user-mark" aria-hidden="true">
                <span>{initials}</span>
              </span>
              <span className="profile-name">{name}</span>
              <svg
                className="profile-chevron"
                viewBox="0 0 16 16"
                aria-hidden="true"
              >
                <path d="m4 6 4 4 4-4" />
              </svg>
            </button>
            <div
              id="account-profile"
              className="profile-popup"
              hidden={!profileOpen}
            >
              {email && <p className="profile-email">{email}</p>}
              <SignOutButton redirectUrl="/">
                <button type="button">Sign out</button>
              </SignOutButton>
            </div>
          </div>
        </header>
        <main id="main" tabIndex={-1} ref={mainRef}>
          {children}
        </main>
        <footer className="workspace-footer">
          <p>© 2026 Conn Castle Studios. All rights reserved.</p>
          <nav className="workspace-footer-links" aria-label="Legal">
            <a href="/privacy">Privacy Policy</a>
            <a href="/terms">Terms of Service</a>
          </nav>
        </footer>
      </div>
    </div>
  );
}
