import { downloadRenewals } from "../../../../lib/licensing-aws";
import {
  downloadRenewalBoundary,
  handleDownloadRenewal,
} from "../../../../lib/download-renewal";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export { GET } from "../[kind]/route";
export function POST(request: Request) {
  return downloadRenewalBoundary("download_renewal", async () =>
    handleDownloadRenewal(request, await downloadRenewals()),
  );
}
