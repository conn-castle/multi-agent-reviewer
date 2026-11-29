"use client";
import { useEffect, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
type Preview = {
  request_id: string;
  revision: number;
  installation_revision: number;
  installation_id: string;
  release_id: string;
  version: string;
  status: string;
};
export default function DownloadRenewalApproval({ id }: { id: string }) {
  const [preview, setPreview] = useState<Preview | null>(null),
    [message, setMessage] = useState("Loading download request…"),
    [busy, setBusy] = useState(false),
    [decision, setDecision] = useState<"approve" | "deny" | null>(null),
    [retry, setRetry] = useState(false),
    [signIn, setSignIn] = useState(false),
    [read, setRead] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    let current = true;
    setBusy(true);
    setRetry(false);
    setPreview(null);
    // At most three safe reads; a visible Retry remains after exhaustion.
    void (async () => {
      for (let attempt = 0; attempt < 3; attempt++) {
        if (!current) return;
        let transportFailure = true;
        try {
          const response = await fetch(
            `/api/account/download-renewal?id=${encodeURIComponent(id)}`,
            {
              cache: "no-store",
              signal: AbortSignal.any([
                controller.signal,
                AbortSignal.timeout(10000),
              ]),
            },
          );
          if (!current) return;
          if (response.status === 401) {
            setSignIn(true);
            setMessage(
              "Sign in to your MAR account to continue this download request.",
            );
            return;
          }
          const value = await response.json();
          if (!current) return;
          transportFailure = false;
          if (!response.ok) {
            if (
              [408, 429, 500, 502, 503, 504].includes(response.status) &&
              attempt < 2
            ) {
              const delay = response.headers.get("Retry-After");
              // Do not retry earlier than an explicit server deadline. Long
              // waits stay visible and under the owner's control.
              if (!delay || (/^\d+$/.test(delay) && Number(delay) <= 2)) {
                await new Promise((resolve) =>
                  setTimeout(
                    resolve,
                    delay
                      ? Math.max(1, Number(delay)) * 1000
                      : (attempt + 1) * 500,
                  ),
                );
                continue;
              }
            }
            throw new Error(
              value.message || "Download request unavailable. Retry shortly.",
            );
          }
          setSignIn(false);
          setPreview(value);
          setMessage(
            value.status === "ready"
              ? "Download access renewed. Return to AWS installation progress, then continue setup."
              : value.status === "denied"
                ? "This download request was declined. Request a new renewal from AWS installation progress if needed."
                : "Confirm fresh temporary download access for your existing AWS installation.",
          );
          return;
        } catch (error) {
          if (!current) return;
          if (transportFailure && attempt < 2) {
            await new Promise((resolve) =>
              setTimeout(resolve, (attempt + 1) * 500),
            );
            continue;
          }
          setMessage(
            error instanceof Error
              ? error.message
              : "Download request unavailable. Retry shortly.",
          );
          setRetry(true);
          return;
        }
      }
    })().finally(() => {
      if (current) setBusy(false);
    });
    return () => {
      current = false;
      controller.abort();
    };
  }, [id, read]);
  async function decide(deny: boolean) {
    if (!preview || busy) return;
    setBusy(true);
    setDecision(deny ? "deny" : "approve");
    try {
      const response = await fetch("/api/account/download-renewal", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        signal: AbortSignal.timeout(10000),
        body: JSON.stringify({
          request_id: id,
          revision: preview.revision,
          installation_revision: preview.installation_revision,
          confirmed: true,
          ...(deny ? { deny: true } : {}),
        }),
      });
      if (response.status === 401) {
        setPreview(null);
        setSignIn(true);
        setMessage(
          "Sign in to your MAR account to continue this download request.",
        );
        return;
      }
      const value = await readJSONResponse(
        response,
        deny
          ? "Declining this download request could not be confirmed."
          : "Approval could not be confirmed.",
        (data) => typeof data.status === "string",
      );
      setPreview({ ...preview, status: value.status });
      setMessage(
        value.status === "denied"
          ? "This download request was declined. Request a new renewal from AWS installation progress if needed."
          : "Download access renewed for 8 hours. Return to AWS installation progress, then continue setup.",
      );
    } catch {
      // The mutation may have committed. Only read saved status before exposing
      // another confirmation; never automatically repeat the POST.
      setPreview(null);
      setMessage(
        deny
          ? "Declining this download request could not be confirmed. Check saved status before trying again."
          : "Approval could not be confirmed. Check saved status before trying again.",
      );
      setRetry(true);
    } finally {
      setBusy(false);
      setDecision(null);
    }
  }
  return (
    <section className="connection-approval" aria-labelledby="renewal-title">
      <p className="eyebrow">AWS installation</p>
      <h1 id="renewal-title">Renew download access</h1>
      <p role="status">{message}</p>
      {signIn ? (
        <div className="actions">
          <a
            className="button"
            href={`/sign-in?${new URLSearchParams({ redirect_url: `/account/download-renewal?id=${encodeURIComponent(id)}` })}`}
          >
            Sign in and continue
          </a>
        </div>
      ) : (
        retry && (
          <div className="actions">
            <button disabled={busy} onClick={() => setRead(read + 1)}>
              Retry / check saved status
            </button>
          </div>
        )
      )}
      {preview && (
        <>
          <p>
            Saved release: <strong>{preview.version}</strong>
          </p>
          <p>
            This grants temporary private downloads and public-profile access
            for the same installation. Your administrator, setup access, license
            and account connections stay unchanged.
          </p>
          {preview.status === "pending" && (
            <div className="actions">
              <button
                className="primary"
                disabled={busy}
                onClick={() => void decide(false)}
              >
                {busy && decision === "approve"
                  ? "Renewing…"
                  : "Renew download access"}
              </button>
              <button
                type="button"
                disabled={busy}
                onClick={() => void decide(true)}
              >
                {busy && decision === "deny" ? "Declining…" : "Decline"}
              </button>
            </div>
          )}
          <details className="renewal-identifiers">
            <summary>Installation and release identifiers</summary>
            <dl className="renewal-facts">
              <div>
                <dt>Installation ID</dt>
                <dd>
                  <code>{preview.installation_id}</code>
                </dd>
              </div>
              <div>
                <dt>Release ID</dt>
                <dd>
                  <code>{preview.release_id}</code>
                </dd>
              </div>
            </dl>
          </details>
        </>
      )}
    </section>
  );
}
