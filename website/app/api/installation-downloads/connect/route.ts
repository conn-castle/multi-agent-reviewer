import { licensing } from "../../../../lib/licensing-aws";
import { handleSetupConnection } from "../../../../lib/installation-connection";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export { GET } from "../[kind]/route";
export function POST(request: Request) {
  return handleSetupConnection(request, licensing);
}
