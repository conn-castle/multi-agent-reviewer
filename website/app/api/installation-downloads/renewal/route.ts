import { downloadRenewals } from "../../../../lib/licensing-aws";
import { handleDownloadRenewal } from "../../../../lib/download-renewal";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export { GET } from "../[kind]/route";
export function POST(request: Request) {
  return handleDownloadRenewal(request, async () => ({
    service: await downloadRenewals(),
  }));
}
