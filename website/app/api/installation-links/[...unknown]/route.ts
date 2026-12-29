// Unknown paths keep the API's JSON 404 instead of Next's HTML page.
import { unknownLicenseOperation } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export {
  unknownLicenseOperation as GET,
  unknownLicenseOperation as POST,
  unknownLicenseOperation as PUT,
  unknownLicenseOperation as DELETE,
  unknownLicenseOperation as PATCH,
};
