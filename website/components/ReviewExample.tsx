"use client";

import { useEffect, useState } from "react";

const originals = {
  codex: {
    number: 2,
    title: "Redact payment data before logging",
    text: "The new log entry includes the full payment event. It can expose billing details. Log an event ID instead of the payload.",
    source: "Codex",
  },
  claude: {
    number: 1,
    title: "Preserve the idempotency key",
    text: "The retry no longer passes event.key to send. A retry can create another charge instead of reusing the original request. Keep the same key on every attempt.",
    source: "Claude",
  },
  antigravity: {
    number: 2,
    title: "Avoid logging the payment payload",
    text: "Logging event records billing details in the application logs. Use a redacted record containing only the event ID and retry status.",
    source: "Antigravity",
  },
  grok: {
    number: 1,
    title: "A retry must reuse the original key",
    text: "Removing the second argument loses the idempotency key. If the first request succeeded but its response was lost, the retry can charge twice.",
    source: "Grok",
  },
  muse: {
    number: 2,
    title: "Log the event ID, not the whole event",
    text: "The full event contains customer billing data. Replace this log with the event ID so the retry remains traceable without copying the payload into logs.",
    source: "Muse",
  },
};
const consolidated = [
  {
    number: 1,
    title: "Keep the key. Avoid a second charge.",
    text: "Carry the original idempotency key into every retry. A missing key can turn a retry into another payment.",
    source: "Claude · Grok",
  },
  {
    number: 2,
    title: "Leave payment data out of the logs.",
    text: "Log the event ID and retry status, rather than the full billing payload.",
    source: "Codex · Antigravity · Muse",
  },
];
type Reviewer = "all" | keyof typeof originals;

export default function ReviewExample() {
  const [selected, setSelected] = useState<Reviewer>("all");
  useEffect(() => {
    function sync() {
      const key = window.location.hash.slice(1).replace(/^review-/, "");
      setSelected(
        Object.hasOwn(originals, key) ? (key as keyof typeof originals) : "all",
      );
      if (window.location.hash.startsWith("#review-"))
        document.getElementById("review")?.scrollIntoView();
    }
    sync();
    window.addEventListener("hashchange", sync);
    return () => window.removeEventListener("hashchange", sync);
  }, []);
  const findings = selected === "all" ? consolidated : [originals[selected]];
  return (
    <section
      id="review"
      className="review-example"
      aria-labelledby="review-title"
    >
      <div className="section-caption">
        <h2 id="review-title">See what each agent found.</h2>
        <span>
          Inspect the independent findings and the consolidated review in this
          example.
        </span>
      </div>
      <div className="workbench">
        <div className="pr-head">
          <span className="pr-glyph" aria-hidden="true">
            <svg
              width="18"
              height="18"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.6"
            >
              <circle cx="6" cy="5" r="2.5" />
              <circle cx="6" cy="19" r="2.5" />
              <circle cx="18" cy="19" r="2.5" />
              <path d="M6 7.5v9m12 0V10a5 5 0 0 0-5-5h-2m3-3-3 3 3 3" />
            </svg>
          </span>
          <strong>Handle failed payment retries</strong>
          <span className="example-label">EXAMPLE PR #42</span>
        </div>
        <div className="example-main">
          <div
            className="diff"
            aria-label="Illustrative code change with two review annotations"
          >
            <div className="file-label">
              payments/retry.ts <span style={{ float: "right" }}>+3 −1</span>
            </div>
            <div className="code-lines">
              <div className="code-line">
                <span className="line-no">18</span>
                <span>{"async function retry(event) {"}</span>
              </div>
              <div className="code-line del">
                <span className="line-no">19</span>
                <span>− send(event, event.key);</span>
              </div>
              <div className="code-line add">
                <span className="line-no">19</span>
                <span>
                  + await send(event); <span className="code-mark">①</span>
                </span>
              </div>
              <div className="code-line add">
                <span className="line-no">20</span>
                <span>
                  + log.info(event); <span className="code-mark">②</span>
                </span>
              </div>
              <div className="code-line add">
                <span className="line-no">21</span>
                <span>+ return &apos;sent&apos;;</span>
              </div>
              <div className="code-line">
                <span className="line-no">22</span>
                <span>{"}"}</span>
              </div>
            </div>
            <p className="diff-note">
              ① Keep retries safe.
              <br />② Keep sensitive data out of logs.
            </p>
          </div>
          <div className="review-panel">
            <div
              className="review-tabs"
              role="group"
              aria-label="Inspect the example reviews"
            >
              {(["all", ...Object.keys(originals)] as Reviewer[]).map((key) => {
                const count = key === "all" ? consolidated.length : 1;
                return (
                  <button
                    key={key}
                    type="button"
                    aria-pressed={selected === key}
                    onClick={() => {
                      window.location.hash =
                        key === "all" ? "review" : "review-" + key;
                    }}
                  >
                    <span>
                      {key === "all" ? "Consolidated" : originals[key].source}
                    </span>
                    <span className="review-tab-count" aria-hidden="true">
                      {count}
                    </span>
                  </button>
                );
              })}
            </div>
            <div id="example-findings" aria-live="polite" aria-atomic="true">
              {findings.map((finding) => (
                <article key={finding.number} className="finding">
                  <div className="finding-meta">
                    {selected === "all"
                      ? "Consolidated finding "
                      : "Original example finding "}
                    {finding.number}
                  </div>
                  <h3>{finding.title}</h3>
                  <p>{finding.text}</p>
                  <p className="sources">Source: {finding.source}</p>
                </article>
              ))}
            </div>
          </div>
        </div>
        <div className="example-foot">
          <strong>
            {selected === "all"
              ? "5 reviewers → 1 consolidated review"
              : originals[selected].source + " · Original example finding"}
          </strong>
          <span className="delivery-label">
            <svg
              viewBox="0 0 24 24"
              width="22"
              height="22"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.6"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12Z" />
              <circle cx="12" cy="12" r="3" />
            </svg>
            Delivered in GitHub
          </span>
        </div>
      </div>
      <p className="demo-note">
        Choose a name to read its original example finding. In MAR, you choose
        your reviewers; attribution stays attached to the consolidated review.
      </p>
    </section>
  );
}
