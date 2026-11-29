import type { ReactNode } from "react";
import ClerkShell from "../../components/ClerkShell";

export default function ConnectLayout({ children }: { children: ReactNode }) {
  return <ClerkShell>{children}</ClerkShell>;
}
