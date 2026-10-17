"use client";
import { useCallback, useEffect, useRef, useState } from "react";
import { ClientResponseError, readJSONResponse } from "../lib/client-response";

type Preview = {
  link_id: string;
  label: string;
  use: string | null;
  expires_at: string;
  status: string;
};
export default function ConnectApproval({ email }: { email: string }) {
  const code = useRef<string | null>(null),
    started = useRef(false);
  const [use, setUse] = useState(""),
    [confirmed, setConfirmed] = useState(false);
  const [preview, setPreview] = useState<Preview | null>(null);
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [result, setResult] = useState("");
  const refresh = useCallback(async () => {
    setBusy(true);
    setError("");
    try {
      const response = await fetch("/api/connect", {
        cache: "no-store",
        signal: AbortSignal.timeout(30_000),
        ...(code.current
          ? {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ code: code.current }),
            }
          : {}),
      });
      const value = await readJSONResponse(
        response,
        "The connection request could not be loaded. Refresh status to retry. If the code is invalid or expired, reopen the approval link from your AWS dashboard.",
        (value) =>
          typeof value.link_id === "string" &&
          typeof value.label === "string" &&
          typeof value.expires_at === "string" &&
          typeof value.status === "string" &&
          (value.use === null ||
            ["commercial", "noncommercial"].includes(value.use)),
      );
      setPreview(value);
      if (code.current) {
        code.current = null;
        const url = new URL(location.href);
        url.searchParams.delete("code");
        history.replaceState(null, "", url.pathname + url.search);
      }
    } catch (failure) {
      // Only authoritative invalid/expired responses discard an unbound code.
      // Network, service and unreadable responses can retry that same code.
      if (
        failure instanceof ClientResponseError &&
        ((failure.status === 400 && failure.code === "invalid_request") ||
          (failure.status === 404 && failure.code === "link_not_found") ||
          (failure.status === 410 && failure.code === "link_expired"))
      )
        code.current = null;
      setPreview(null);
      setError(
        failure instanceof Error ? failure.message : "Refresh to try again.",
      );
    } finally {
      setBusy(false);
    }
  }, []);
  useEffect(() => {
    // React development replays effects. Binding is a foreground browser
    // action and must not issue two competing approval cookies.
    if (started.current) return;
    started.current = true;
    code.current = new URL(location.href).searchParams.get("code");
    void refresh();
  }, [refresh]);
  async function decide(action: "approve" | "deny") {
    if (!preview || busy) return;
    setBusy(true);
    setError("");
    try {
      const response = await fetch(`/api/connect/${action}`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          link_id: preview.link_id,
          ...(action === "approve" && !preview.use
            ? { use, confirmed: use === "commercial" || confirmed }
            : {}),
        }),
        cache: "no-store",
        signal: AbortSignal.timeout(30_000),
      });
      await readJSONResponse(
        response,
        "The approval could not be confirmed. Refresh status before trying again.",
        (value) =>
          value.status === (action === "approve" ? "approved" : "denied"),
      );
      setResult(action === "approve" ? "approved" : "denied");
    } catch (failure) {
      setError(
        failure instanceof Error
          ? failure.message
          : "Refresh to confirm the current connection.",
      );
    } finally {
      setBusy(false);
    }
  }
  return (
    <section className="connection-approval" aria-labelledby="connection-title">
      <p className="eyebrow">AWS installation</p>
      <h1 id="connection-title">Connect to your MAR account</h1>
      <p>
        Signed in as <strong>{email}</strong>
      </p>
      {result ? (
        <div role="status">
          <h2>
            {result === "approved"
              ? "Connection approved"
              : "Connection declined"}
          </h2>
          <p>
            {result === "approved"
              ? "Return to your AWS dashboard. It will securely finish the connection; this approval does not start a review or trial."
              : "This attempt will not connect. Your existing setup is retained."}
          </p>
          <a className="button" href="/account#installations">
            View installations
          </a>
        </div>
      ) : (
        <>
          {preview && (
            <>
              <section className="setting-row">
                <div>
                  <h2>{preview.label}</h2>
                  <p>
                    {preview.use === "noncommercial"
                      ? "Free non-commercial use"
                      : preview.use === "commercial"
                        ? "Commercial use · $5 per licensed GitHub account / month after the trial"
                        : "Choose how this installation will be used before connecting."}
                  </p>
                </div>
              </section>
              <p>
                Only approve an installation you are connecting from your own
                AWS dashboard. Source code, PRs, reviews and provider
                credentials stay in your AWS account.
              </p>
              <p>
                Linking retains your original trial and account selections.
                Opening this page approves nothing.
              </p>
              {!preview.use && (
                <fieldset>
                  <legend>How will you use this installation?</legend>
                  <label className="checkbox">
                    <input
                      type="radio"
                      name="installation-use"
                      checked={use === "commercial"}
                      onChange={() => {
                        setUse("commercial");
                        setConfirmed(false);
                      }}
                    />
                    Commercial · $5 per licensed GitHub account / month after
                    the trial
                  </label>
                  <label className="checkbox">
                    <input
                      type="radio"
                      name="installation-use"
                      checked={use === "noncommercial"}
                      onChange={() => {
                        setUse("noncommercial");
                        setConfirmed(false);
                      }}
                    />
                    Non-commercial · Free
                  </label>
                  {use === "noncommercial" && (
                    <label className="checkbox">
                      <input
                        type="checkbox"
                        checked={confirmed}
                        onChange={(event) => setConfirmed(event.target.checked)}
                      />
                      I confirm this installation will be used only for
                      non-commercial purposes.
                    </label>
                  )}
                </fieldset>
              )}
              {["failed", "expired"].includes(preview.status) && (
                <p role="status">
                  This connection attempt could not finish. Start a new
                  connection from your AWS dashboard; your existing setup and
                  original trial are retained.
                </p>
              )}
              {preview.status === "denied" && (
                <p role="status">
                  This connection was declined. Start a new connection from your
                  AWS dashboard if you want to try again.
                </p>
              )}
              {["approved", "issuing", "ready", "delivered"].includes(
                preview.status,
              ) && (
                <p role="status">
                  Approval is already recorded. Return to your AWS dashboard to
                  confirm the connection.
                </p>
              )}
              <div className="actions">
                <button
                  className="primary"
                  disabled={
                    busy ||
                    (!preview.use &&
                      (!use || (use === "noncommercial" && !confirmed))) ||
                    preview.status !== "pending"
                  }
                  onClick={() => void decide("approve")}
                >
                  Approve connection
                </button>
                <button
                  disabled={busy || preview.status !== "pending"}
                  onClick={() => void decide("deny")}
                >
                  Decline
                </button>
                <button disabled={busy} onClick={() => void refresh()}>
                  Refresh status
                </button>
              </div>
            </>
          )}
          {busy && !preview && <p role="status">Loading connection…</p>}
        </>
      )}
      {error && (
        <div className="field-error" role="alert">
          {error}
          <div className="actions">
            <button disabled={busy} onClick={() => void refresh()}>
              Refresh status
            </button>
            <a href="/account#installations">Your installations</a>
          </div>
        </div>
      )}
      {!preview && !busy && !result && !code.current && (
        <form
          className="form-stack"
          onSubmit={(event) => {
            event.preventDefault();
            code.current = String(
              new FormData(event.currentTarget).get("code") ?? "",
            )
              .trim()
              .toLowerCase();
            void refresh();
          }}
        >
          <label htmlFor="connection-code">Connection code</label>
          <p>
            Opening the approval link from your AWS dashboard includes this
            automatically. Enter it here only if you opened this page
            separately.
          </p>
          <input
            id="connection-code"
            name="code"
            autoComplete="off"
            required
            pattern="[a-fA-F0-9]{32}"
            maxLength={32}
          />
          <button type="submit">Load connection</button>
        </form>
      )}
    </section>
  );
}
