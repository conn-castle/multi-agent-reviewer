import type { Metadata } from "next";
import { authenticationConfigured } from "../../../lib/auth";
import AuthUnavailable from "../../../components/AuthUnavailable";
import AuthLayout from "../../../components/AuthLayout";

export const metadata: Metadata = { title: "Create your account" };
export const dynamic = "force-dynamic";
export default async function SignUpPage() {
  const authenticationReady = await authenticationConfigured();
  const { SignUp } = await import("@clerk/nextjs");
  return (
    <AuthLayout>
      {authenticationReady ? (
        <SignUp routing="path" path="/sign-up" signInUrl="/sign-in" />
      ) : (
        <AuthUnavailable />
      )}
    </AuthLayout>
  );
}
