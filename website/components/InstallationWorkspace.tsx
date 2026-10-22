"use client";

import { useRef, type ReactNode } from "react";
import AccountFrame from "./AccountFrame";

export default function InstallationWorkspace({
  name,
  email,
  commercialRelevant,
  children,
}: {
  name: string;
  email: string | null;
  commercialRelevant: boolean;
  children: ReactNode;
}) {
  const mainRef = useRef<HTMLElement>(null);
  return (
    <AccountFrame
      name={name}
      email={email}
      view="installations"
      title="Install MAR"
      commercialRelevant={commercialRelevant}
      mainRef={mainRef}
    >
      {children}
    </AccountFrame>
  );
}
