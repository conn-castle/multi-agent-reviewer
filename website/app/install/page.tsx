import type { Metadata } from "next";
import InstallationIntro from "../../components/InstallationIntro";

export const metadata: Metadata = { title: "Install in AWS" };
export default async function Install({
  searchParams,
}: {
  searchParams: Promise<{ purpose?: string; installation?: string }>;
}) {
  const { purpose, installation } = await searchParams;
  return (
    <InstallationIntro
      installationId={installation}
      initialPurpose={
        purpose === "commercial" || purpose === "noncommercial" ? purpose : ""
      }
    />
  );
}
