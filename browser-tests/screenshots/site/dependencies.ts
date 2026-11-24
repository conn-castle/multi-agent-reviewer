import { cookies } from "next/headers";
import accounts from "../visual-fixture/accounts.json";

async function selected() {
  const name = (await cookies()).get("mar_visual_account")?.value ?? "empty";
  const fixture = accounts[name as keyof typeof accounts];
  if (!fixture) throw new Error("Synthetic account storage is unavailable.");
  return fixture;
}

export function accountStore() {
  return { workspace: async () => (await selected()).workspace };
}

export async function licensing() {
  return {
    accountTrial: async () => (await selected()).trial,
    installations: async () => (await selected()).installations,
  };
}
