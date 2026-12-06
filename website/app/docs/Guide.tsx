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

export type GuideSection = {
  id: string;
  label: string;
};

export default function Guide({
  path,
  title,
  description,
  sections,
  children,
}: {
  path: (typeof documentationLinks)[number][0];
  title: string;
  description: string;
  sections?: readonly GuideSection[];
  children: ReactNode;
}) {
  const currentIndex = documentationLinks.findIndex(([href]) => href === path);
  const currentLabel =
    currentIndex >= 0 ? documentationLinks[currentIndex][1] : "Docs";
  const previous =
    currentIndex > 0 ? documentationLinks[currentIndex - 1] : null;
  const next =
    currentIndex >= 0 && currentIndex < documentationLinks.length - 1
      ? documentationLinks[currentIndex + 1]
      : null;

  return (
    <div className={`docs-layout${sections?.length ? " has-toc" : ""}`}>
      <details className="docs-mobile-nav">
        <summary>
          <span className="docs-mobile-nav-eyebrow">Docs</span>
          <strong>{currentLabel}</strong>
        </summary>
        <nav aria-label="Documentation pages">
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
      </details>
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
        {sections && sections.length > 0 && (
          <nav className="docs-toc-inline" aria-label="On this page">
            <p className="docs-toc-heading">On this page</p>
            <ul>
              {sections.map((section) => (
                <li key={section.id}>
                  <a href={`#${section.id}`}>{section.label}</a>
                </li>
              ))}
            </ul>
          </nav>
        )}
        {children}
        {(previous || next) && (
          <nav className="docs-pager" aria-label="Guide navigation">
            {previous ? (
              <a className="docs-pager-link" href={previous[0]}>
                <span className="docs-pager-direction">← Previous</span>
                <strong>{previous[1]}</strong>
              </a>
            ) : (
              <span />
            )}
            {next && (
              <a className="docs-pager-link docs-pager-next" href={next[0]}>
                <span className="docs-pager-direction">Next →</span>
                <strong>{next[1]}</strong>
              </a>
            )}
          </nav>
        )}
      </article>
      {sections && sections.length > 0 && (
        <aside className="docs-toc-rail" aria-label="On this page">
          <p className="docs-toc-heading">On this page</p>
          <ul>
            {sections.map((section) => (
              <li key={section.id}>
                <a href={`#${section.id}`}>{section.label}</a>
              </li>
            ))}
          </ul>
        </aside>
      )}
    </div>
  );
}
