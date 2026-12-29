// Unknown paths keep the API's JSON 404 instead of Next's HTML page.
import { unknownLicenseOperation as handle } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as DELETE,
  handle as PATCH,
};
