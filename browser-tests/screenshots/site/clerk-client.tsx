"use client";

import { useEffect, useState, type ReactNode } from "react";

export function ClerkProvider({ children }: { children: ReactNode }) {
  return children;
}

export function Show({ when, children }: { when: string; children: ReactNode }) {
  const [signedIn, setSignedIn] = useState<boolean>();
  useEffect(() => {
    setSignedIn(document.cookie.split("; ").includes("mar_visual_auth=signed-in"));
  }, []);
  return signedIn !== undefined && (when === "signed-in") === signedIn ? children : null;
}

export function SignOutButton({ children }: { children: ReactNode }) {
  return children;
}

export function SignIn(): never {
  throw new Error("Clerk's hosted sign-in widget requires a real Clerk environment.");
}

export const SignUp = SignIn;
