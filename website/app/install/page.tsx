import type { Metadata } from "next";
import InstallationIntro from "../../components/InstallationIntro";

export const metadata: Metadata = { title: "Install in AWS" };
export default async function Install({
  searchParams,
}: {
  searchParams: Promise<{
    purpose?: string;
    installation?: string;
    step?: string;
  }>;
}) {
  const { purpose, installation, step } = await searchParams;
  return (
    <InstallationIntro
      installationId={installation}
      continueSetup={step === "continue"}
      initialPurpose={
        purpose === "commercial" || purpose === "noncommercial" ? purpose : ""
      }
    />
  );
}
