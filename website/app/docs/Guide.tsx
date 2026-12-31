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

type GuideSection = {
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

  const pageLinks = documentationLinks.map(([href, label]) => (
    <a key={href} href={href} aria-current={href === path ? "page" : undefined}>
      {label}
    </a>
  ));
  const sectionLinks = sections && sections.length > 0 && (
    <>
      <p className="docs-toc-heading">On this page</p>
      <ul>
        {sections.map((section) => (
          <li key={section.id}>
            <a href={`#${section.id}`}>{section.label}</a>
          </li>
        ))}
      </ul>
    </>
  );

  return (
    <div className={`docs-layout${sections?.length ? " has-toc" : ""}`}>
      <details className="docs-mobile-nav">
        <summary>
          <span className="docs-mobile-nav-eyebrow">Docs</span>
          <strong>{currentLabel}</strong>
        </summary>
        <nav aria-label="Documentation pages">{pageLinks}</nav>
      </details>
      <nav className="docs-navigation" aria-label="Documentation">
        {pageLinks}
      </nav>
      <article className="docs-article" aria-labelledby="docs-title">
        <h1 id="docs-title">{title}</h1>
        <p className="docs-intro">{description}</p>
        {sectionLinks && (
          <nav className="docs-toc-inline" aria-label="On this page">
            {sectionLinks}
          </nav>
        )}
        {children}
        {(previous || next) && (
          <nav className="docs-pager" aria-label="Guide navigation">
            {previous && (
              <a className="docs-pager-link" href={previous[0]}>
                <span className="docs-pager-arrow" aria-hidden="true">
                  ←
                </span>
                <span className="docs-pager-label">
                  <span className="docs-pager-direction">Previous</span>
                  <strong>{previous[1]}</strong>
                </span>
              </a>
            )}
            {next && (
              <a className="docs-pager-link docs-pager-next" href={next[0]}>
                <span className="docs-pager-label">
                  <span className="docs-pager-direction">Next</span>
                  <strong>{next[1]}</strong>
                </span>
                <span className="docs-pager-arrow" aria-hidden="true">
                  →
                </span>
              </a>
            )}
          </nav>
        )}
      </article>
      {sectionLinks && (
        <aside className="docs-toc-rail" aria-label="On this page">
          {sectionLinks}
        </aside>
      )}
    </div>
  );
}
