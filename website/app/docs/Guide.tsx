import type { ReactNode } from "react";
import "./docs.css";

const documentationLinks = [
  ["/docs", "Overview"],
  ["/docs/aws-setup", "Choose your AWS accounts"],
  ["/docs/install", "Install MAR"],
  ["/docs/aws-installation-link", "AWS installation link"],
  ["/docs/reviews", "Run and recover reviews"],
  ["/docs/manage", "Manage your installation"],
  ["/docs/troubleshooting", "Troubleshoot setup"],
] as const;

export default function Guide({
  path,
  title,
  description,
  children,
}: {
  path: (typeof documentationLinks)[number][0];
  title: string;
  description: string;
  children: ReactNode;
}) {
  return (
    <div className="docs-layout">
      <nav className="docs-navigation" aria-label="Documentation">
        {documentationLinks.map(([href, label]) => (
          <a
            key={href}
            href={href}
            aria-current={href === path ? "page" : undefined}
          >
            {label}
          </a>
        ))}
      </nav>
      <article className="docs-article" aria-labelledby="docs-title">
        <h1 id="docs-title">{title}</h1>
        <p className="docs-intro">{description}</p>
        {children}
      </article>
    </div>
  );
}
