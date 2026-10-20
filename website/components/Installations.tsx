"use client";
import { useCallback, useEffect, useRef, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
import InstallationProgress from "./InstallationProgress";
import {
  awsSetupConsoleURL,
  type InstallationSelection,
} from "../lib/installation-selection";
export type Installation = {
  id: string;
  label: string;
  status: string;
  use: "commercial" | "noncommercial" | null;
  revision: number;
  created_at?: string | null;
  selection?: InstallationSelection | null;
  installer_interface?: number;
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
      Number.isSafeInteger(item.revision) &&
      (item.created_at == null ||
        (typeof item.created_at === "string" &&
          Number.isFinite(Date.parse(item.created_at)))) &&
      (item.selection == null ||
        (item.selection.administrator &&
          Number.isSafeInteger(item.selection.administrator.id) &&
          item.selection.administrator.id > 0 &&
          typeof item.selection.administrator.login === "string" &&
          /^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(
            item.selection.administrator.login,
          ) &&
          typeof item.selection.region === "string" &&
          /^(us|eu|ap|sa|ca|me|af|il|mx)-[a-z]+-\d+$/.test(
            item.selection.region,
          ) &&
          (item.selection.awsAccountId === null ||
            /^\d{12}$/.test(item.selection.awsAccountId)))),
  );
async function readInstallations(): Promise<Installation[]> {
  const response = await fetch("/api/account/installations", {
    cache: "no-store",
    signal: AbortSignal.timeout(30_000),
  });
  const value = await readJSONResponse(
    response,
    "Installations could not be loaded. Try again shortly.",
    validInstallations,
  );
  return value.installations;
}
function installationStatus(status: string) {
  switch (status) {
    case "connected":
      return "Connected";
    case "disconnected":
      return "Disconnected";
    case "connection_incomplete":
      return "Connection incomplete";
    case "unlinked":
      return "Setup incomplete";
    case "pending":
      return "Connecting";
    default:
      return "Status unavailable";
  }
}
const ignoreKnownProgress = () => {};
function installationIdentity(item: Installation) {
  const name = item.selection?.awsAccountId
    ? `AWS account ${item.selection.awsAccountId}`
    : item.label;
  return item.selection ? `${name}, ${item.selection.region}` : name;
}

function StatusIcon({ status }: { status: string }) {
  return (
    <svg viewBox="0 0 20 20" aria-hidden="true">
      <circle cx="10" cy="10" r="8" />
      {status === "connected" ? (
        <path d="m6 10 3 3 5-6" />
      ) : ["unlinked", "pending"].includes(status) ? (
        <path d="M10 5v5l3 2" />
      ) : status === "disconnected" ? (
        <path d="m6 6 8 8" />
      ) : (
        <path d="M10 5v6m0 3v1" />
      )}
    </svg>
  );
}

export default function Installations({
  initial,
  onChange,
  selectedSeats,
  billedSeats,
}: {
  initial?: Installation[];
  onChange?: (items: Installation[]) => void;
  selectedSeats: number;
  billedSeats: number;
}) {
  const [items, setItems] = useState<Installation[]>(initial ?? []),
    [loading, setLoading] = useState(initial === undefined);
  const [error, setError] = useState(""),
    [saveError, setSaveError] = useState(""),
    [busy, setBusy] = useState(false),
    [selected, setSelected] = useState<Installation | null>(null);
  const [use, setUse] = useState(""),
    [confirmed, setConfirmed] = useState(false);
  const modal = useRef<HTMLDialogElement>(null);
  const progressModal = useRef<HTMLDialogElement>(null);
  const [viewing, setViewing] = useState<Installation | null>(null);
  const load = useCallback(async () => {
    setLoading(true);
    setError("");
    try {
      const saved = await readInstallations();
      setItems(saved);
      onChange?.(saved);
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
    if (selected) modal.current?.showModal();
    else modal.current?.close();
  }, [selected]);
  useEffect(() => {
    if (viewing) progressModal.current?.showModal();
    else progressModal.current?.close();
  }, [viewing]);
  async function save() {
    if (!selected || busy) return;
    setBusy(true);
    setSaveError("");
    try {
      const response = await fetch("/api/account/installations/use", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            installation_id: selected.id,
            confirmed: true,
            use,
            revision: selected.revision,
          }),
          cache: "no-store",
          signal: AbortSignal.timeout(30_000),
        }),
        value = await readJSONResponse(
          response,
          "The license change could not be confirmed.",
          validInstallations,
        );
      setItems(value.installations);
      onChange?.(value.installations);
      setSelected(null);
    } catch (failure) {
      const reason =
        failure instanceof Error
          ? failure.message
          : "The license change could not be confirmed.";
      try {
        const saved = await readInstallations();
        setItems(saved);
        onChange?.(saved);
        const current = saved.find((item) => item.id === selected.id);
        if (!current) {
          setSaveError(
            `${reason} This installation is no longer listed for your account. Close this dialog to review your installations.`,
          );
        } else if (current.use === use) {
          setSelected(null);
        } else {
          setSelected(current);
          setSaveError(
            `${reason} We checked your saved license: ${current.use === "commercial" ? "Commercial" : current.use === "noncommercial" ? "Non-commercial" : "not selected"}. Your selection is retained; try saving again.`,
          );
        }
      } catch {
        setSaveError(
          `${reason} We also couldn’t check the saved license. Your selection is retained; try saving again shortly.`,
        );
      }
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
        <section
          className="installation-section"
          aria-label="Your installations"
        >
          <div className="installation-overview">
            <p>
              <strong>
                {items.length}{" "}
                {items.length === 1 ? "installation" : "installations"}
              </strong>
            </p>
            <span>Choose a status for connection details.</span>
          </div>
          <div className="installation-table-frame">
            <table
              className="account-table installation-table"
              aria-label="AWS installations"
            >
              <thead>
                <tr>
                  <th scope="col">AWS account / region</th>
                  <th scope="col">GitHub setup admin</th>
                  <th
                    scope="col"
                    title="When setup began; this is not an installation completion date."
                  >
                    Date started
                  </th>
                  <th scope="col">License type</th>
                  <th scope="col">Connection</th>
                </tr>
              </thead>
              <tbody>
                {items.map((item) => (
                  <tr key={item.id}>
                    <td data-label="AWS account / region">
                      <div className="installation-identity">
                        <strong className="installation-name installation-account-id">
                          {item.selection?.awsAccountId ??
                            "Account not recorded"}
                        </strong>
                        {item.selection ? (
                          <a
                            className="installation-aws-link"
                            href={awsSetupConsoleURL(
                              item.selection.region,
                              item.installer_interface,
                            )}
                            target="_blank"
                            rel="noopener noreferrer"
                            aria-label={`Open AWS setup stack in ${item.selection.region} for ${item.selection.awsAccountId ?? item.label}`}
                            title={`Open setup stack in AWS. Check that you are signed in to ${item.selection.awsAccountId ?? "the installation’s AWS account"}.`}
                          >
                            {item.selection.region}
                            <svg viewBox="0 0 20 20" aria-hidden="true">
                              <path d="M8 4H4v12h12v-4M10 3h7v7M9 11l8-8" />
                            </svg>
                          </a>
                        ) : (
                          <span className="installation-detail">
                            Region not recorded
                          </span>
                        )}
                      </div>
                      {item.label.trim().toLowerCase() !==
                        "aws installation" && (
                        <span className="installation-detail">
                          {item.label}
                        </span>
                      )}
                    </td>
                    <td data-label="GitHub setup admin">
                      {item.selection ? (
                        <span
                          className="installation-admin"
                          title="The administrator selected during setup. Manage current administrators in your AWS dashboard."
                        >
                          @{item.selection.administrator.login}
                        </span>
                      ) : (
                        <span className="installation-detail">
                          Not recorded
                        </span>
                      )}
                    </td>
                    <td data-label="Date started">
                      {item.created_at ? (
                        <time dateTime={item.created_at}>
                          {new Date(item.created_at).toLocaleDateString(
                            undefined,
                            {
                              year: "numeric",
                              month: "short",
                              day: "numeric",
                            },
                          )}
                        </time>
                      ) : (
                        <span className="installation-detail">
                          Not recorded
                        </span>
                      )}
                    </td>
                    <td data-label="License type">
                      <div className="installation-license-type">
                        <span>
                          {item.use === "noncommercial"
                            ? "Non-commercial"
                            : item.use === "commercial"
                              ? "Commercial"
                              : "Not selected"}
                        </span>
                        {item.use === "commercial" && (
                          <span
                            className="installation-license-count"
                            title="Account-wide billed seats, shared across all commercial installations"
                          >
                            {billedSeats} billed{" "}
                            {billedSeats === 1 ? "seat" : "seats"}
                          </span>
                        )}
                        {item.use === "noncommercial" && (
                          <span className="installation-license-count">
                            Free
                          </span>
                        )}
                        <button
                          className="installation-license-edit"
                          aria-label={`Change license type for ${installationIdentity(item)}`}
                          title="Change license type"
                          onClick={() => {
                            setSaveError("");
                            setUse(item.use ?? "");
                            setConfirmed(false);
                            setSelected(item);
                          }}
                        >
                          <svg viewBox="0 0 20 20" aria-hidden="true">
                            <path d="m12 4 4 4M4 12 14 2l4 4L8 16l-5 1Z" />
                          </svg>
                        </button>
                      </div>
                    </td>
                    <td data-label="Connection">
                      <button
                        className={`installation-state ${item.status}`}
                        aria-label={`${installationStatus(item.status)}. View details for ${installationIdentity(item)}`}
                        aria-haspopup="dialog"
                        onClick={() => setViewing(item)}
                      >
                        <StatusIcon status={item.status} />
                        {installationStatus(item.status)}
                        <svg viewBox="0 0 20 20" aria-hidden="true">
                          <path d="m8 5 5 5-5 5" />
                        </svg>
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          {items.some((item) => item.use === "commercial") && (
            <p className="installation-license-note">
              <strong>
                Billed seats are shared across commercial installations.
              </strong>{" "}
              {selectedSeats} GitHub{" "}
              {selectedSeats === 1 ? "account" : "accounts"} selected.{" "}
              <a href="#accounts">
                Manage licensed accounts <span aria-hidden="true">→</span>
              </a>
            </p>
          )}
          <details className="help-disclosure installation-metadata-help">
            <summary>About installation dates and administrators</summary>
            <p>
              Date started is when setup began, including installations still in
              progress.
            </p>
            <p>
              GitHub setup admin records the person selected during setup. It
              does not update when administrators or GitHub usernames change.
              Manage current administrators in your AWS dashboard; changing the
              owner requires an authorized AWS operator.
            </p>
          </details>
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
        ref={progressModal}
        className="installation-progress-dialog"
        aria-labelledby="installation-progress-title"
        onCancel={() => setViewing(null)}
        onClose={() => setViewing(null)}
        onClick={(event) => {
          if (event.target !== event.currentTarget) return;
          const bounds = event.currentTarget.getBoundingClientRect();
          if (
            event.clientX < bounds.left ||
            event.clientX > bounds.right ||
            event.clientY < bounds.top ||
            event.clientY > bounds.bottom
          )
            setViewing(null);
        }}
      >
        {viewing && (
          <>
            <div className="dialog-header">
              <div>
                <span className="installation-dialog-eyebrow">
                  Installation details
                </span>
                <h2 id="installation-progress-title">
                  {installationStatus(viewing.status)}
                </h2>
              </div>
              <button
                className="close"
                aria-label="Close installation details"
                onClick={() => setViewing(null)}
              >
                ×
              </button>
            </div>
            <dl className="installation-modal-context">
              <div>
                <dt>AWS account</dt>
                <dd>{viewing.selection?.awsAccountId ?? "Not recorded"}</dd>
              </div>
              <div>
                <dt>Region</dt>
                <dd>{viewing.selection?.region ?? "Not recorded"}</dd>
              </div>
              <div>
                <dt>GitHub setup admin</dt>
                <dd>
                  {viewing.selection
                    ? `@${viewing.selection.administrator.login}`
                    : "Not recorded"}
                </dd>
              </div>
            </dl>
            <InstallationProgress
              installation={viewing}
              onKnown={ignoreKnownProgress}
              showSteps
            />
            {!["unlinked", "pending"].includes(viewing.status) && (
              <div className="installation-connection-detail">
                <h3>MAR account connection</h3>
                <p>
                  {viewing.status === "connected"
                    ? "This installation is linked to your MAR account. Manage provider connections and review settings in your AWS dashboard."
                    : viewing.status === "disconnected"
                      ? "This installation is disconnected from your MAR account. Open your AWS dashboard and choose Connect MAR account to reconnect your existing installation."
                      : viewing.status === "connection_incomplete"
                        ? "The MAR account connection has not finished. Open your AWS dashboard to check the connection and complete the remaining steps."
                        : "We could not determine this installation’s connection status. Open your existing AWS setup to check its current state."}
                </p>
              </div>
            )}
            <div className="dialog-actions">
              <button onClick={() => setViewing(null)}>Close</button>
              <a
                className="button primary"
                href={
                  viewing.selection &&
                  ["unlinked", "pending"].includes(viewing.status)
                    ? awsSetupConsoleURL(
                        viewing.selection.region,
                        viewing.installer_interface,
                      )
                    : `/install?installation=${viewing.id}&step=continue`
                }
                target={
                  viewing.selection &&
                  ["unlinked", "pending"].includes(viewing.status)
                    ? "_blank"
                    : undefined
                }
                rel={
                  viewing.selection &&
                  ["unlinked", "pending"].includes(viewing.status)
                    ? "noopener noreferrer"
                    : undefined
                }
              >
                {viewing.selection &&
                ["unlinked", "pending"].includes(viewing.status)
                  ? "Open AWS setup ↗"
                  : viewing.status === "connected"
                    ? "Manage installation →"
                    : "Continue setup →"}
              </a>
            </div>
          </>
        )}
      </dialog>
      <dialog
        ref={modal}
        aria-labelledby="installation-dialog-title"
        onClose={() => setSelected(null)}
        onClick={(event) => {
          if (busy || event.target !== event.currentTarget) return;
          const bounds = event.currentTarget.getBoundingClientRect();
          if (
            event.clientX < bounds.left ||
            event.clientX > bounds.right ||
            event.clientY < bounds.top ||
            event.clientY > bounds.bottom
          )
            setSelected(null);
        }}
        onCancel={(event) => {
          if (busy) event.preventDefault();
          else setSelected(null);
        }}
      >
        {selected && (
          <>
            <div className="dialog-header">
              <h2 id="installation-dialog-title">
                License type for{" "}
                {selected.selection?.awsAccountId
                  ? `AWS account ${selected.selection.awsAccountId}`
                  : selected.label}
              </h2>
            </div>
            <p>
              This changes only this installation. Other installations, selected
              GitHub accounts and the original commercial trial are retained.
            </p>
            <p className="installation-seat-management">
              Commercial seats are shared across your installations.{" "}
              <a
                href="/account#accounts"
                onClick={(event) => {
                  if (busy) event.preventDefault();
                  else setSelected(null);
                }}
                aria-disabled={busy || undefined}
              >
                Manage licensed accounts →
              </a>
            </p>
            <fieldset disabled={busy}>
              <legend>License type</legend>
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
                Commercial · $5 per licensed GitHub account / month after the
                shared trial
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
                  disabled={busy}
                  onChange={(event) => setConfirmed(event.target.checked)}
                />
                I confirm this installation will be used only for non-commercial
                purposes.
              </label>
            )}
            {saveError && <p role="alert">{saveError}</p>}
            <div className="dialog-actions">
              <button disabled={busy} onClick={() => setSelected(null)}>
                Cancel
              </button>
              <button
                className="primary"
                disabled={
                  busy || !use || (use === "noncommercial" && !confirmed)
                }
                onClick={() => void save()}
              >
                {busy ? "Saving…" : "Save license type"}
              </button>
            </div>
          </>
        )}
      </dialog>
    </>
  );
}
