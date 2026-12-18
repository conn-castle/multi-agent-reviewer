import type { Metadata } from "next";
import { authenticationUiReady } from "../../../lib/request-authentication";
import AuthUnavailable from "../../../components/AuthUnavailable";
import AuthLayout from "../../../components/AuthLayout";

export const metadata: Metadata = {
  title: "Create your account",
  referrer: "strict-origin",
};
export const dynamic = "force-dynamic";
export default async function SignUpPage() {
  // Import Clerk only once its secret is loaded; see components/ClerkShell.tsx.
  const SignUp = (await authenticationUiReady())
    ? (await import("@clerk/nextjs")).SignUp
    : null;
  return (
    <AuthLayout>
      {SignUp ? (
        <SignUp routing="path" path="/sign-up" signInUrl="/sign-in" />
      ) : (
        <AuthUnavailable />
      )}
    </AuthLayout>
  );
}
