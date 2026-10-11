import type { ReactNode } from "react";
import ReviewIllustration from "./ReviewIllustration";

export default function AuthLayout({ children }: { children: ReactNode }) {
  return (
    <section className="auth-page">
      <a className="back" href="/">
        ← Back to home
      </a>
      <div className="auth-layout">
        <div className="auth-illustration">
          <ReviewIllustration />
        </div>
        <div className="auth-form">{children}</div>
      </div>
    </section>
  );
}
