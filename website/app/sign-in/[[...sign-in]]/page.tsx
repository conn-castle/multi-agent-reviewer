import type { Metadata } from "next";
import { authenticationConfigured } from "../../../lib/auth";
import AuthUnavailable from "../../../components/AuthUnavailable";
import AuthLayout from "../../../components/AuthLayout";

export const metadata: Metadata = { title: "Sign in" };
export const dynamic = "force-dynamic";
export default async function SignInPage() {
  const authenticationReady = await authenticationConfigured();
  const { SignIn } = await import("@clerk/nextjs");
  return (
    <AuthLayout>
      {authenticationReady ? (
        <SignIn routing="path" path="/sign-in" signUpUrl="/sign-up" />
      ) : (
        <AuthUnavailable />
      )}
    </AuthLayout>
  );
}
