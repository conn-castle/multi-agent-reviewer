import { licensing } from "../../../../../lib/licensing-aws";
import { claimInstallationLink } from "../../../../../lib/license-http";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
async function handle(
  request: Request,
  { params }: { params: Promise<{ link_id: string }> },
) {
  return claimInstallationLink(request, licensing, (await params).link_id);
}
export {
  handle as GET,
  handle as POST,
  handle as PUT,
  handle as DELETE,
  handle as PATCH,
};
