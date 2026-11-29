import { redirect } from "next/navigation";

export const dynamic = "force-dynamic";

export default async function GetStarted({
  searchParams,
}: {
  searchParams: Promise<{ purpose?: string }>;
}) {
  const { purpose } = await searchParams;
  redirect(
    purpose === "commercial" || purpose === "noncommercial"
      ? `/install?purpose=${purpose}`
      : "/install",
  );
}
