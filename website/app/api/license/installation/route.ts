import { licensing } from "../../../../lib/licensing-aws";
import { handleLicense } from "../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
const handle = (request: Request) =>
  handleLicense(request, licensing, "installation");
export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as DELETE,
  handle as PATCH,
};
