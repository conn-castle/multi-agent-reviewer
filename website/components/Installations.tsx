"use client";
import { useCallback, useEffect, useRef, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
export type Installation = {
  id: string;
  label: string;
  status: string;
  use: "commercial" | "noncommercial" | null;
  revision: number;
};
export const validInstallations = (value: { installations?: unknown }) =>
  Array.isArray(value.installations) &&
  value.installations.every(
    (item) =>
      item &&
      typeof item.id === "string" &&
      typeof item.label === "string" &&
      typeof item.status === "string" &&
      (item.use === null ||
        ["commercial", "noncommercial"].includes(item.use)) &&
      Number.isSafeInteger(item.revision),
  );
export default function Installations({
  initial,
  onChange,
}: {
  initial?: Installation[];
  onChange?: (items: Installation[]) => void;
}) {
  const [items, setItems] = useState<Installation[]>(initial ?? []),
    [loading, setLoading] = useState(initial === undefined);
  const [error, setError] = useState(""),
    [saveError, setSaveError] = useState(""),
    [busy, setBusy] = useState(false),
    [selected, setSelected] = useState<Installation | null>(null);
  const [editingUse, setEditingUse] = useState(false),
    [use, setUse] = useState(""),
    [confirmed, setConfirmed] = useState(false);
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
      onChange?.(value.installations);
    } catch (failure) {
      setItems([]);
      setError(
        failure instanceof Error ? failure.message : "Refresh to try again.",
      );
    } finally {
      setLoading(false);
    }
  }, [onChange]);
  useEffect(() => {
    if (initial === undefined) void load();
  }, [load, initial]);
  useEffect(() => {
    setSaveError("");
    if (selected) modal.current?.showModal();
    else modal.current?.close();
  }, [selected]);
  async function save() {
    if (!selected || busy) return;
    setBusy(true);
    setSaveError("");
    try {
      const response = await fetch(
          `/api/account/installations/${editingUse ? "use" : "disconnect"}`,
          {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              installation_id: selected.id,
              confirmed: true,
              ...(editingUse ? { use, revision: selected.revision } : {}),
            }),
            cache: "no-store",
            signal: AbortSignal.timeout(30_000),
          },
        ),
        value = await readJSONResponse(
          response,
          "The change could not be confirmed. Refresh installations before trying again.",
          validInstallations,
        );
      setItems(value.installations);
      onChange?.(value.installations);
      setSelected(null);
    } catch (failure) {
      setSaveError(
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
                  <th scope="col">Use</th>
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
                    <td>
                      {item.use === "noncommercial"
                        ? "Free non-commercial"
                        : item.use === "commercial"
                          ? "Commercial"
                          : "Choose use"}
                    </td>
                    <td className="account-status">
                      {item.status === "connected"
                        ? "Connected"
                        : item.status === "disconnected"
                          ? "Disconnected"
                          : item.status === "connection_incomplete"
                            ? "Connection incomplete"
                            : item.status === "unlinked"
                              ? "Not connected"
                              : "Awaiting private key delivery"}
                    </td>
                    <td className="row-action">
                      {item.status === "unlinked" && (
                        <a
                          className="button"
                          href={`/install?installation=${item.id}`}
                        >
                          Retry installation
                        </a>
                      )}
                      <button
                        aria-label={`Change use for ${item.label}`}
                        onClick={() => {
                          setEditingUse(true);
                          setUse(item.use ?? "");
                          setConfirmed(false);
                          setSelected(item);
                        }}
                      >
                        Change use
                      </button>
                      <button
                        onClick={() => {
                          setEditingUse(false);
                          setSelected(item);
                        }}
                      >
                        {[
                          "unlinked",
                          "disconnected",
                          "connection_incomplete",
                        ].includes(item.status)
                          ? item.status === "unlinked"
                            ? "Connect"
                            : "Reconnect"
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
            Start by installing MAR in your AWS account. If you already have an
            installation, choose Connect MAR account in its AWS dashboard and
            approve the connection here. No keys to copy.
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
                {editingUse
                  ? `Use for ${selected.label}`
                  : [
                        "unlinked",
                        "disconnected",
                        "connection_incomplete",
                      ].includes(selected.status)
                    ? "Connect from your AWS dashboard"
                    : `Disconnect ${selected.label}?`}
              </h2>
            </div>
            {editingUse ? (
              <>
                <p>
                  This changes only this installation. Other installations,
                  selected GitHub accounts and the original commercial trial are
                  retained.
                </p>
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
                    the shared trial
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
                </fieldset>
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
              </>
            ) : (
              <p>
                {["unlinked", "disconnected", "connection_incomplete"].includes(
                  selected.status,
                )
                  ? "Choose Connect or Reconnect in this installation’s AWS dashboard. It opens our website with the code included. Sign in to this same MAR account and approve the connection."
                  : "Only this installation’s licensing connection is revoked. Its use declaration, billing, GitHub setup, reviewer connections, AWS resources and original trial are retained."}
              </p>
            )}
            {saveError && <p role="alert">{saveError}</p>}
            <div className="dialog-actions">
              <button disabled={busy} onClick={() => setSelected(null)}>
                {["unlinked", "disconnected", "connection_incomplete"].includes(
                  selected.status,
                )
                  ? "Close"
                  : "Cancel"}
              </button>
              {editingUse ? (
                <button
                  className="primary"
                  disabled={
                    busy || !use || (use === "noncommercial" && !confirmed)
                  }
                  onClick={() => void save()}
                >
                  Save installation use
                </button>
              ) : (
                !["unlinked", "disconnected", "connection_incomplete"].includes(
                  selected.status,
                ) && (
                  <button
                    className="danger-button"
                    disabled={busy}
                    onClick={() => void save()}
                  >
                    Disconnect installation
                  </button>
                )
              )}
              {saveError && (
                <button
                  disabled={busy}
                  onClick={() => {
                    setSelected(null);
                    void load();
                  }}
                >
                  Refresh installations
                </button>
              )}
            </div>
          </>
        )}
      </dialog>
    </>
  );
}
