"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";

export default function UseDeclaration({
  initialPurpose,
}: {
  initialPurpose: string;
}) {
  const [purpose, setPurpose] = useState(initialPurpose);
  const [confirmed, setConfirmed] = useState(false);
  const [error, setError] = useState("");
  const router = useRouter();
  return (
    <section className="setup">
      <a className="back" href="/">
        ← Back to home
      </a>
      <p className="eyebrow">Let&apos;s get you set up</p>
      <h1>How will you use MAR?</h1>
      <p className="lead">
        Both options include the full dashboard, all supported reviewers, and
        browser installation in your AWS account.
      </p>
      <form
        className="use-form"
        onSubmit={(event) => {
          event.preventDefault();
          if (!purpose || (purpose === "noncommercial" && !confirmed)) return;
          try {
            // A browser preference, not a paid license or entitlement.
            sessionStorage.setItem("mar-use", purpose);
            router.push("/install");
          } catch {
            setError(
              "Your browser could not save your selection. Allow storage for this website, then try again.",
            );
          }
        }}
      >
        <fieldset>
          <legend className="sr-only">
            Will you use MAR for commercial purposes?
          </legend>
          <label className="choice">
            <input
              type="radio"
              name="purpose"
              value="noncommercial"
              required
              checked={purpose === "noncommercial"}
              onChange={() => {
                setPurpose("noncommercial");
                setConfirmed(false);
              }}
            />
            <span className="choice-content">
              <strong>Non-commercial use</strong>
              <span className="detail">
                I will use MAR only for non-commercial purposes.
              </span>
            </span>
            <span className="choice-price">Free</span>
          </label>
          <label className="choice">
            <input
              type="radio"
              name="purpose"
              value="commercial"
              required
              checked={purpose === "commercial"}
              onChange={() => {
                setPurpose("commercial");
                setConfirmed(false);
              }}
            />
            <span className="choice-content">
              <strong>Commercial use</strong>
              <span className="detail">
                I will use MAR for commercial purposes.
              </span>
            </span>
            <span className="choice-price">$5 / GitHub account / month</span>
          </label>
        </fieldset>
        {purpose === "noncommercial" && (
          <div className="notice">
            <label className="confirm">
              <input
                type="checkbox"
                required
                checked={confirmed}
                onChange={(event) => setConfirmed(event.target.checked)}
              />
              <span>
                I confirm that I will use MAR only for non-commercial purposes.
              </span>
            </label>
          </div>
        )}
        {purpose === "commercial" && (
          <div className="notice commercial-notice">
            <strong>
              Commercial use requires a paid license after the trial.
            </strong>
            <p>
              Try MAR for 14 days, starting with your first real review. No card
              is required. Afterward, new reviews pause until you purchase a
              $5/GitHub-account/month commercial license; past results remain
              available.
            </p>
          </div>
        )}
        {error && <p role="alert">{error}</p>}
        <div className="actions">
          <button
            className="button"
            type="submit"
            disabled={!purpose || (purpose === "noncommercial" && !confirmed)}
          >
            Continue <span aria-hidden="true">→</span>
          </button>
        </div>
        <p className="quiet-note">
          AWS costs and provider subscriptions are separate, including during
          the trial.
        </p>
      </form>
    </section>
  );
}
