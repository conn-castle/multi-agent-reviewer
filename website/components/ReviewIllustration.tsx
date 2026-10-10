export default function ReviewIllustration() {
  return (
    <div
      className="hero-visual"
      aria-label="Independent reviewers contributing to one GitHub review"
    >
      <div className="art-panel" aria-hidden="true"></div>
      <div className="rear-sheet" aria-hidden="true"></div>
      <div className="hero-sheet">
        <div className="sheet-header">
          <img src="/github.svg" width="24" height="24" alt="" />
          <span>Your pull request</span>
          <small>Illustration</small>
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
            ↗
          </span>
          <div>
            <h3>Independent perspectives.</h3>
            <p>Each agent reviews the same changes.</p>
          </div>
        </div>
        <div className="sheet-finding">
          <span className="sheet-row-symbol" aria-hidden="true">
            ↳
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
    </div>
  );
}
