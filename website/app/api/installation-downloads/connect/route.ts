import { licensing } from "../../../../lib/licensing-aws";
import {
  handleSetupConnection,
  setupConnectionBoundary,
} from "../../../../lib/installation-connection";
export const runtime = "nodejs";
export const dynamic = "force-dynamic";
export { GET } from "../[kind]/route";
export function POST(request: Request) {
  return setupConnectionBoundary(async () =>
    handleSetupConnection(request, await licensing()),
  );
}
