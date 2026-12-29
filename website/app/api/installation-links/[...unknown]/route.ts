import { licensing } from "../../../../lib/licensing-aws";
import {
  handleLicense,
  unknownLicenseOperation,
} from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";

async function handle(
  request: Request,
  { params }: { params: Promise<{ unknown: string[] }> },
) {
  // The original claim URL accepted any casing of the final segment.
  const { unknown: parts } = await params;
  if (parts.length === 2 && parts[1].toLowerCase() === "claim")
    return handleLicense(request, licensing, { claim: parts[0] });
  return unknownLicenseOperation(request);
}
export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as DELETE,
  handle as PATCH,
};
