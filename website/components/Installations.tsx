"use client";
import { useCallback, useEffect, useRef, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
type Installation = { id: string; label: string; status: string };
const validInstallations = (value: { installations?: unknown }) =>
  Array.isArray(value.installations) &&
  value.installations.every(
    (item) =>
      item &&
      typeof item.id === "string" &&
      typeof item.label === "string" &&
      typeof item.status === "string",
  );
export default function Installations() {
  const [items, setItems] = useState<Installation[]>([]),
    [loading, setLoading] = useState(true);
  const [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [selected, setSelected] = useState<Installation | null>(null);
  const modal = useRef<HTMLDialogElement>(null);
  const load = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const response = await fetch("/api/account/installations", {
          cache: "no-store",
          signal: AbortSignal.timeout(30_000),
        }),
        value = await readJSONResponse(
          response,
          "Installations could not be loaded. Refresh to try again.",
          validInstallations,
        );
      setItems(value.installations);
    } catch (failure) {
      setItems([]);
      setError(
        failure instanceof Error ? failure.message : "Refresh to try again.",
      );
    } finally {
      setLoading(false);
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load]);
  useEffect(() => {
    if (selected) modal.current?.showModal();
    else modal.current?.close();
  }, [selected]);
  async function disconnect() {
    if (!selected || busy) return;
    setBusy(true);
    setError("");
    try {
      const response = await fetch("/api/account/installations/disconnect", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            installation_id: selected.id,
            confirmed: true,
          }),
          cache: "no-store",
          signal: AbortSignal.timeout(30_000),
        }),
        value = await readJSONResponse(
          response,
          "Disconnection could not be confirmed. Refresh installations before trying again.",
          validInstallations,
        );
      setItems(value.installations);
      setSelected(null);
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
    <>
      {loading ? (
        <p role="status">Loading installations…</p>
      ) : error ? (
        <div role="alert" className="field-error">
          {error}
          <div className="actions">
            <button onClick={() => void load()}>Refresh installations</button>
          </div>
        </div>
      ) : items.length ? (
        <section className="table-section">
          <div className="table-frame">
            <table
              className="account-table installation-table"
              aria-label="Linked AWS installations"
            >
              <thead>
                <tr>
                  <th scope="col">Installation</th>
                  <th scope="col" className="status-column">
                    Status
                  </th>
                  <th scope="col" className="action-column">
                    Actions
                  </th>
                </tr>
              </thead>
              <tbody>
                {items.map((item) => (
                  <tr key={item.id}>
                    <td className="account-name">
                      <strong>{item.label}</strong>
                    </td>
                    <td className="account-status">
                      {item.status === "connected"
                        ? "Connected"
                        : item.status === "disconnected"
                          ? "Disconnected"
                          : item.status === "connection_incomplete"
                            ? "Connection incomplete"
                            : "Awaiting private key delivery"}
                    </td>
                    <td className="row-action">
                      <button onClick={() => setSelected(item)}>
                        {["disconnected", "connection_incomplete"].includes(
                          item.status,
                        )
                          ? "Reconnect"
                          : "Disconnect"}
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      ) : (
        <section className="empty-state">
          <h2>No linked installations</h2>
          <p>
            Choose Connect MAR account in your AWS dashboard. The approval link
            includes the code; no keys to copy.
          </p>
        </section>
      )}
      <dialog
        ref={modal}
        aria-labelledby="installation-dialog-title"
        onCancel={(event) => {
          if (busy) event.preventDefault();
          else setSelected(null);
        }}
      >
        {selected && (
          <>
            <div className="dialog-header">
              <h2 id="installation-dialog-title">
                {["disconnected", "connection_incomplete"].includes(
                  selected.status,
                )
                  ? "Reconnect from your AWS dashboard"
                  : `Disconnect ${selected.label}?`}
              </h2>
            </div>
            <p>
              {["disconnected", "connection_incomplete"].includes(
                selected.status,
              )
                ? "Choose Reconnect in this installation’s AWS dashboard. It opens our website with the code included. Sign in to this same MAR account and approve the connection."
                : "Only this installation’s licensing connection is revoked. Billing, GitHub setup, reviewer connections, AWS resources and the original trial are retained."}
            </p>
            {error && <p role="alert">{error}</p>}
            <div className="dialog-actions">
              <button disabled={busy} onClick={() => setSelected(null)}>
                {["disconnected", "connection_incomplete"].includes(
                  selected.status,
                )
                  ? "Close"
                  : "Cancel"}
              </button>
              {!["disconnected", "connection_incomplete"].includes(
                selected.status,
              ) && (
                <button
                  className="danger-button"
                  disabled={busy}
                  onClick={() => void disconnect()}
                >
                  Disconnect installation
                </button>
              )}
            </div>
          </>
        )}
      </dialog>
    </>
  );
}
