import type { Metadata } from "next";
import UseDeclaration from "../../components/UseDeclaration";

export const metadata: Metadata = { title: "Get started" };

export default async function GetStarted({
  searchParams,
}: {
  searchParams: Promise<{ purpose?: string }>;
}) {
  const { purpose } = await searchParams;
  return (
    <UseDeclaration
      initialPurpose={
        purpose === "commercial" || purpose === "noncommercial" ? purpose : ""
      }
    />
  );
}
