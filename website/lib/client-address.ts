import { isIP } from "node:net";

// CloudFront appends the viewer's address after any viewer-supplied values.
// Never use the first value, which a caller can forge.
export function trustedClientAddress(request: Request): string {
  const address = request.headers
    .get("x-forwarded-for")
    ?.split(",")
    .at(-1)
    ?.trim();
  if (!address || !isIP(address))
    throw new Error("The trusted client address is missing.");
  return address;
}
