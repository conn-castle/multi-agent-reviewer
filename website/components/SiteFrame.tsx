"use client";

import type { ReactNode } from "react";
import { usePathname } from "next/navigation";
import Header from "./Header";
import Footer from "./Footer";

export default function SiteFrame({
  children,
  authenticationReady,
}: {
  children: ReactNode;
  authenticationReady: boolean;
}) {
  const pathname = usePathname();
  const workspace = pathname === "/account" || pathname.startsWith("/account/");
  return (
    <>
      <a className="skip" href="#main">
        Skip to content
      </a>
      {workspace ? (
        children
      ) : (
        <div className="shell">
          <Header authenticationReady={authenticationReady} />
          <main id="main">{children}</main>
          <Footer />
        </div>
      )}
    </>
  );
}
