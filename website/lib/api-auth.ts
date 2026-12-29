import { json } from "./license-http.ts";
import { requestAuthenticationReady } from "./request-authentication.ts";

export async function requestOwner() {
  if (!(await requestAuthenticationReady()))
    throw new Error("Website authentication is unavailable.");
  const { auth } = await import("@clerk/nextjs/server");
  return (await auth()).userId;
}

export async function apiOwner(message: string): Promise<string | Response> {
  return (
    (await requestOwner()) ?? json(401, { error: "sign_in_required", message })
  );
}
