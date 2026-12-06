import type { ReactNode } from "react";
import { authenticationUiReady } from "../lib/request-authentication";

const authElements = {
  rootBox: { width: "100%", minWidth: "0" },
  cardBox: { width: "100%", minWidth: "0" },
  card: { padding: "32px 24px" },
  headerTitle: {
    fontSize: "28px",
    lineHeight: "1.25",
    letterSpacing: "-0.5px",
  },
  headerSubtitle: {
    fontSize: "15px",
    lineHeight: "1.5",
    marginTop: "8px",
  },
  socialButtons: {
    display: "flex",
    flexDirection: "column",
    gap: "14px",
  },
  socialButtonsBlockButton: {
    minHeight: "52px",
    padding: "12px 16px",
    gap: "12px",
  },
  socialButtonsBlockButtonText: { flex: "1", textAlign: "left" },
  formButtonPrimary: {
    borderRadius: "100px",
    minHeight: "48px",
    fontSize: "16px",
    fontWeight: "600",
    boxShadow: "none",
  },
  lastAuthenticationStrategyBadge: {
    display: "inline-flex",
    alignItems: "center",
    height: "auto",
    minHeight: "26px",
    position: "static",
    transform: "none",
    order: "1",
    flexShrink: "0",
    marginLeft: "auto",
    padding: "4px 8px",
    fontSize: "12px",
    lineHeight: "1.4",
  },
} as const;

export default async function ClerkShell({
  children,
}: {
  children: ReactNode;
}) {
  const authenticationReady = await authenticationUiReady();
  if (!authenticationReady) return <>{children}</>;
  // Clerk's server SDK reads its secret once, when first imported. Import it
  // only after the secret is loaded, or it keeps an empty key until restart.
  const { ClerkProvider } = await import("@clerk/nextjs");
  return (
    <ClerkProvider
      signInUrl="/sign-in"
      signUpUrl="/sign-up"
      signInFallbackRedirectUrl="/account"
      signUpFallbackRedirectUrl="/account"
      localization={{ socialButtonsBlockButton: "{{provider|titleize}}" }}
      appearance={{
        variables: {
          colorPrimary: "#963f31",
          fontFamily: "Inter, sans-serif",
          fontSize: "17px",
        },
        signIn: { elements: authElements },
        signUp: { elements: authElements },
      }}
    >
      {children}
    </ClerkProvider>
  );
}
