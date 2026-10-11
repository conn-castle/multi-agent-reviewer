import { handleContact } from "../../../lib/contact";
import { loadContactDependencies } from "../../../lib/contact-aws";

export const runtime = "nodejs";

export async function POST(request: Request) {
  return handleContact(request, () => loadContactDependencies(request));
}
