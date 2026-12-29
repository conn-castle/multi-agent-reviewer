import { AccountError } from "./account.ts";
import { json } from "./license-http.ts";
import { requestAuthenticationReady } from "./request-authentication.ts";

export async function requestOwner() {
  if (!(await requestAuthenticationReady()))
    throw new Error("Website authentication is unavailable.");
  const { auth } = await import("@clerk/nextjs/server");
  return (await auth()).userId;
}

export async function apiOwner(
  message: string,
  format: "standard" | "message_only" | "request_id" = "standard",
): Promise<string | Response> {
  const owner = await requestOwner();
  if (owner) return owner;
  // Billing uses safely() to attach its request ID to the error.
  if (format === "request_id")
    throw new AccountError(401, "sign_in_required", message);
  return json(
    401,
    format === "message_only"
      ? { message }
      : { error: "sign_in_required", message },
  );
}
