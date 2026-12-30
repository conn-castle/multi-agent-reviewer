import { headers } from "next/headers";
import { accountStore } from "./account-store.ts";
import { licensing } from "./licensing-aws.ts";
import { recordAccountAcquisition } from "./server-analytics.ts";

/** Loads the saved account and licensing state shared by server-rendered pages. */
export async function loadAccountPage(owner: string) {
  const store = accountStore();
  const workspace = await store.workspace(owner);
  const [service] = await Promise.all([
    licensing(),
    recordAccountAcquisition(
      store,
      workspace.account.id,
      (await headers()).get("cookie"),
    ),
  ]);
  const [trial, installations] = await Promise.all([
    service.accountTrial(workspace.account.id),
    service.installations(workspace.account),
  ]);
  return { workspace, trial, installations };
}
