"use client";

import ErrorPage from "../error";

export default function VisualErrorPage() {
  return (
    <ErrorPage
      error={Object.assign(new Error("Synthetic page failure"), { digest: "visual-example-42" })}
      reset={() => window.location.reload()}
    />
  );
}
