"use client";

import type { ReactNode } from "react";
import { usePathname } from "next/navigation";
import Header from "./Header";
import Footer from "./Footer";

export default function SiteFrame({
  children,
  authenticationReady = false,
}: {
  children: ReactNode;
  authenticationReady?: boolean;
}) {
  const pathname = usePathname();
  // Account pages beneath /account, such as download renewal, are standalone
  // flows that keep the public site frame.
  const workspace = pathname === "/account";
  const installation = pathname === "/install";
  return (
    <>
      <a className="skip" href="#main">
        Skip to content
      </a>
      {workspace || installation ? (
        children
      ) : (
        <PublicFrame authenticationReady={authenticationReady}>
          {children}
        </PublicFrame>
      )}
    </>
  );
}

export function PublicFrame({
  children,
  authenticationReady = false,
}: {
  children: ReactNode;
  authenticationReady?: boolean;
}) {
  return (
    <div className="shell">
      <Header authenticationReady={authenticationReady} />
      <main id="main">{children}</main>
      <Footer />
    </div>
  );
}
