export default function ReviewIllustration() {
  return (
    <figure
      className="hero-visual"
      aria-label="Illustration: independent reviewers contributing to one GitHub review"
    >
      <div className="art-panel" aria-hidden="true"></div>
      <div className="rear-sheet" aria-hidden="true"></div>
      <div className="hero-sheet">
        <div className="sheet-header">
          <img src="/github.svg" width="24" height="24" alt="" />
          <span>Your pull request</span>
        </div>
        <h2>One review in GitHub.</h2>
        <div className="sheet-reviewers" aria-label="Supported reviewers">
          <span>Codex</span>
          <span>Claude</span>
          <span>Antigravity</span>
          <span>Grok</span>
          <span>Muse</span>
        </div>
        <div className="sheet-finding">
          <span className="sheet-row-symbol" aria-hidden="true">
            <svg
              width="20"
              height="20"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
              strokeLinecap="round"
              strokeLinejoin="round"
            >
              <circle cx="8" cy="8" r="3" />
              <circle cx="16" cy="8" r="3" />
              <circle cx="12" cy="16" r="3" />
            </svg>
          </span>
          <div>
            <h3>Independent perspectives.</h3>
            <p>Each agent reviews the same changes.</p>
          </div>
        </div>
        <div className="sheet-finding">
          <span className="sheet-row-symbol" aria-hidden="true">
            <svg
              width="20"
              height="20"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
              strokeLinecap="round"
              strokeLinejoin="round"
            >
              <path d="M12 3 3 7.5 12 12l9-4.5Z" />
              <path d="m3 12 9 4.5 9-4.5" />
              <path d="m3 16.5 9 4.5 9-4.5" />
            </svg>
          </span>
          <div>
            <h3>Overlapping findings, grouped.</h3>
            <p>Every source stays attached.</p>
          </div>
        </div>
        <div className="sheet-end">
          <img src="/logo.svg" alt="" width="25" height="25" />
          <span>Brought together by MAR.</span>
        </div>
      </div>
    </figure>
  );
}
