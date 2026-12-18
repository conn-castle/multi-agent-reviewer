import type { Metadata } from "next";
import { authenticationUiReady } from "../../../lib/request-authentication";
import AuthUnavailable from "../../../components/AuthUnavailable";
import AuthLayout from "../../../components/AuthLayout";

export const metadata: Metadata = {
  title: "Sign in",
  referrer: "strict-origin",
};
export const dynamic = "force-dynamic";
export default async function SignInPage() {
  // Import Clerk only once its secret is loaded; see components/ClerkShell.tsx.
  const SignIn = (await authenticationUiReady())
    ? (await import("@clerk/nextjs")).SignIn
    : null;
  return (
    <AuthLayout>
      {SignIn ? (
        <SignIn routing="path" path="/sign-in" signUpUrl="/sign-up" />
      ) : (
        <AuthUnavailable />
      )}
    </AuthLayout>
  );
}
