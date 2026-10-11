import type { Metadata } from "next";
import InstallationIntro from "../../components/InstallationIntro";

export const metadata: Metadata = { title: "Install in AWS" };
export default function Install() {
  return <InstallationIntro />;
}
