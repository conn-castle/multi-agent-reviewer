import { cookies } from "next/headers";

export async function authenticationUiReady() {
  return (await cookies()).has("mar_visual_auth");
}

export const requestAuthenticationReady = authenticationUiReady;
