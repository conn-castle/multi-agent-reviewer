import { headers } from "next/headers";
import {
  authenticationConfigured,
  authenticationDecisionHeader,
} from "./auth.ts";

// Server auth() needs clerkMiddleware for this request. Follow the proxy's
// decision for the request instead of re-checking configuration here.
export async function requestAuthenticationReady() {
  return (await headers()).get(authenticationDecisionHeader) === "ready";
}

// Clerk UI rendering. An auth route's decision always wins. Only public routes,
// where the proxy forwards no decision, check configuration themselves.
export async function authenticationUiReady() {
  const decision = (await headers()).get(authenticationDecisionHeader);
  return decision === null ? authenticationConfigured() : decision === "ready";
}
