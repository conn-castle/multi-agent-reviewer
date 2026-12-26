"use client";
import {
  isDashboardURL,
  isInstalledGitHubAccount,
  type InstallationDetails,
} from "../lib/installation-details";
import { useCallback, useEffect, useRef, useState } from "react";
import type {
  InstallationStage,
  InstallationProgress as ProgressReport,
} from "../lib/installation-status";
import type { BillingSummary } from "../lib/stripe-types";
import { readJSONResponse } from "../lib/client-response";
import InstallationProgress, {
  installationAction,
} from "./InstallationProgress";
import {
  awsSetupConsoleURL,
  isInstallationSelection,
  type InstallationSelection,
} from "../lib/installation-selection";
export type Installation = {
  id: string;
  label: string;
  status: string;
  use: "commercial" | "noncommercial";
  revision: number;
  created_at: string;
  aws_stage: InstallationStage | null;
  selection?: InstallationSelection | null;
  details?: InstallationDetails | null;
  // Derived by the server, which still authorizes cleanup itself.
  cleanup_available: boolean;
};
export const validInstallations = (value: { installations?: unknown }) =>
  Array.isArray(value.installations) &&
  value.installations.every(
    (item) =>
      item &&
      typeof item.id === "string" &&
      typeof item.label === "string" &&
      typeof item.status === "string" &&
      typeof item.cleanup_available === "boolean" &&
      ["commercial", "noncommercial"].includes(item.use) &&
      Number.isSafeInteger(item.revision) &&
      typeof item.created_at === "string" &&
      Number.isFinite(Date.parse(item.created_at)) &&
      (item.status !== "unlinked" || item.selection) &&
      (item.selection == null || isInstallationSelection(item.selection)) &&
      (item.details == null ||
        (isInstalledGitHubAccount(item.details.github_account) &&
          isDashboardURL(item.details.dashboard_url))),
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
function installationStatus(status: string, stage?: InstallationStage | null) {
  if (status === "unlinked") {
    if (!stage) return "Waiting for AWS";
    return {
      setup_started: "Preparing AWS",
      installing: "Preparing AWS",
      github_setup: "Connect GitHub",
      github_connecting: "Connecting GitHub",
      confirm_installation: "Finish AWS setup",
      completing: "Finishing AWS setup",
      aws_complete: "AWS setup complete",
      needs_attention: "Needs attention",
    }[stage];
  }
  switch (status) {
    case "connected":
      return "Connected";
    case "disconnected":
      return "Disconnected";
    case "connection_incomplete":
      return "Connection incomplete";
    case "pending":
      return "Connecting";
    default:
      return "Status unavailable";
  }
}
const ignoreKnownProgress = () => {};
export function installationIdentity(item: Installation) {
  const name = item.selection?.awsAccountId
    ? `AWS account ${item.selection.awsAccountId}`
    : item.label;
  const aws = item.selection ? `${name}, ${item.selection.region}` : name;
  return item.details ? `@${item.details.github_account.login} · ${aws}` : aws;
}

export function hasDashboard(item: Installation) {
  return (
    item.status !== "unlinked" && isDashboardURL(item.details?.dashboard_url)
  );
}

function installationURL(item: Installation) {
  return hasDashboard(item)
    ? item.details!.dashboard_url
    : `/install?installation=${encodeURIComponent(item.id)}&step=continue`;
}

export function InstallationLinks({
  item,
  className,
  label,
  "aria-label": ariaLabel,
}: {
  item: Installation;
  className: string;
  label: string;
  "aria-label"?: string;
}) {
  const href = installationURL(item);
  const external = href.startsWith("https://");
  return (
    <>
      <a
        className={className}
        aria-label={ariaLabel}
        href={href}
        target={external ? "_blank" : undefined}
        rel={external ? "noopener noreferrer" : undefined}
      >
        {label} {external ? "↗" : "→"}
      </a>
      {external && (
        <a
          className="installation-secondary-action"
          href={`/install?installation=${encodeURIComponent(item.id)}`}
        >
          Can’t open dashboard?
        </a>
      )}
    </>
  );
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

export type CommercialStatus = BillingSummary["licenseStatus"] | undefined;

export function displayStatus(item: Installation, license: CommercialStatus) {
  if (item.use === "commercial" && item.status === "connected") {
    switch (license) {
      case undefined:
        return { status: "pending", label: "License unconfirmed" };
      case "trial_expired":
        return { status: "blocked", label: "Trial expired" };
      case "subscription_expired":
        return { status: "blocked", label: "Subscription expired" };
      case "payment_paused":
        return { status: "blocked", label: "Payment paused" };
    }
  }
  return {
    status: item.status,
    label: installationStatus(item.status, item.aws_stage),
  };
}

function InstallationStatusButton({
  item,
  commercialStatus,
  onClick,
}: {
  item: Installation;
  commercialStatus: CommercialStatus;
  onClick: () => void;
}) {
  const { status, label } = displayStatus(item, commercialStatus);
  return (
    <button
      className={`installation-state ${status}`}
      aria-label={`${label}. View details for ${installationIdentity(item)}`}
      aria-haspopup="dialog"
      title="View installation details"
      onClick={onClick}
    >
      <StatusIcon status={status} />
      {label}
      <svg viewBox="0 0 20 20" aria-hidden="true">
        <path d="m8 5 5 5-5 5" />
      </svg>
    </button>
  );
}

export default function Installations({
  initial,
  onChange,
  selectedSeats,
  commercialRelevant = true,
  commercialStatus,
  onNotice,
}: {
  initial?: Installation[];
  onChange?: (items: Installation[]) => void;
  selectedSeats: number;
  commercialRelevant?: boolean;
  commercialStatus?: CommercialStatus;
  onNotice?: (message: string) => void;
}) {
  const [items, setItems] = useState<Installation[]>(initial ?? []),
    [loading, setLoading] = useState(initial === undefined);
  const [error, setError] = useState(""),
    [saveError, setSaveError] = useState(""),
    [busy, setBusy] = useState(false),
    [selected, setSelected] = useState<Installation | null>(null);
  const [use, setUse] = useState(""),
    [confirmed, setConfirmed] = useState(false);
  const [disconnecting, setDisconnecting] = useState<Installation | null>(null),
    [disconnectError, setDisconnectError] = useState(""),
    [disconnectBusy, setDisconnectBusy] = useState(false);
  const [removing, setRemoving] = useState<Installation | null>(null),
    [removeError, setRemoveError] = useState(""),
    [removeBusy, setRemoveBusy] = useState(false),
    [removeConfirmed, setRemoveConfirmed] = useState(false);
  const modal = useRef<HTMLDialogElement>(null);
  const progressModal = useRef<HTMLDialogElement>(null);
  const disconnectModal = useRef<HTMLDialogElement>(null);
  const removeModal = useRef<HTMLDialogElement>(null);
  const [viewing, setViewing] = useState<Installation | null>(null);
  const viewingID = viewing?.id;
  const updateViewedProgress = useCallback(
    (progress: ProgressReport | null) => {
      if (!progress || !viewingID) return;
      setViewing((previous) =>
        previous?.id === viewingID && previous.aws_stage !== progress.stage
          ? { ...previous, aws_stage: progress.stage }
          : previous,
      );
      setItems((previous) =>
        previous.some(
          (item) => item.id === viewingID && item.aws_stage !== progress.stage,
        )
          ? previous.map((item) =>
              item.id === viewingID
                ? { ...item, aws_stage: progress.stage }
                : item,
            )
          : previous,
      );
    },
    [viewingID],
  );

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
    if (selected && !modal.current?.open) modal.current?.showModal();
    else if (!selected && modal.current?.open) modal.current?.close();
  }, [selected]);
  useEffect(() => {
    if (viewing && !progressModal.current?.open)
      progressModal.current?.showModal();
    else if (!viewing && progressModal.current?.open)
      progressModal.current?.close();
  }, [viewing]);
  useEffect(() => {
    if (disconnecting && !disconnectModal.current?.open)
      disconnectModal.current?.showModal();
    else if (!disconnecting && disconnectModal.current?.open)
      disconnectModal.current?.close();
  }, [disconnecting]);
  useEffect(() => {
    if (removing && !removeModal.current?.open)
      removeModal.current?.showModal();
    else if (!removing && removeModal.current?.open)
      removeModal.current?.close();
  }, [removing]);
  async function removeInstallation() {
    if (!removing || removeBusy || !removeConfirmed) return;
    setRemoveBusy(true);
    setRemoveError("");
    try {
      const response = await fetch("/api/account/installations/remove", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          installation_id: removing.id,
          revision: removing.revision,
          confirmed: true,
        }),
        cache: "no-store",
        signal: AbortSignal.timeout(30_000),
      });
      const value = await readJSONResponse(
        response,
        "Removing this installation could not be confirmed.",
        validInstallations,
      );
      setItems(value.installations);
      onChange?.(value.installations);
      setRemoving(null);
      onNotice?.(
        "Installation removed from MAR. You can now install MAR in that AWS account again.",
      );
    } catch (failure) {
      const reason =
        failure instanceof Error
          ? failure.message
          : "Removing this installation could not be confirmed.";
      try {
        const saved = await readInstallations();
        setItems(saved);
        onChange?.(saved);
        const current = saved.find((item) => item.id === removing.id);
        if (!current) {
          setRemoving(null);
          onNotice?.(
            "Installation removed from MAR. You can now install MAR in that AWS account again.",
          );
        } else if (current.status !== "disconnected") {
          setRemoving(current);
          setRemoveError(
            `${reason} We checked your saved installation: its status is now ${installationStatus(current.status, current.aws_stage)}. Close this dialog and disconnect it before removing.`,
          );
        } else {
          setRemoving(current);
          setRemoveError(
            `${reason} We checked your saved installation: it is still Disconnected. Try removing it again.`,
          );
        }
      } catch {
        setRemoveError(
          `${reason} We also couldn’t check the saved installation status. Try removing it again shortly.`,
        );
      }
    } finally {
      setRemoveBusy(false);
    }
  }
  async function disconnect() {
    if (!disconnecting || disconnectBusy) return;
    setDisconnectBusy(true);
    setDisconnectError("");
    try {
      const response = await fetch("/api/account/installations/disconnect", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          installation_id: disconnecting.id,
          confirmed: true,
        }),
        cache: "no-store",
        signal: AbortSignal.timeout(30_000),
      });
      const value = await readJSONResponse(
        response,
        "Disconnecting this installation could not be confirmed.",
        validInstallations,
      );
      setItems(value.installations);
      onChange?.(value.installations);
      setDisconnecting(null);
      onNotice?.(
        "Installation disconnected. Reconnect anytime from its AWS dashboard.",
      );
    } catch (failure) {
      const reason =
        failure instanceof Error
          ? failure.message
          : "Disconnecting this installation could not be confirmed.";
      try {
        const saved = await readInstallations();
        setItems(saved);
        onChange?.(saved);
        const current = saved.find((item) => item.id === disconnecting.id);
        if (!current) {
          setDisconnectError(
            `${reason} This installation is no longer listed for your account. Close this dialog to review your installations.`,
          );
        } else if (current.status === "disconnected") {
          setDisconnecting(null);
          onNotice?.(
            "Installation disconnected. Reconnect anytime from its AWS dashboard.",
          );
        } else {
          setDisconnecting(current);
          setDisconnectError(
            `${reason} We checked your saved installation: its status is still ${installationStatus(current.status, current.aws_stage)}. Try disconnecting again.`,
          );
        }
      } catch {
        setDisconnectError(
          `${reason} We also couldn’t check the saved installation status. Try disconnecting again shortly.`,
        );
      }
    } finally {
      setDisconnectBusy(false);
    }
  }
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
  const viewedStatus = viewing && displayStatus(viewing, commercialStatus);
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
                {
                  items.filter((item) =>
                    ["unlinked", "pending", "connection_incomplete"].includes(
                      item.status,
                    ),
                  ).length
                }{" "}
                to finish ·{" "}
                {items.filter((item) => item.status === "connected").length}{" "}
                connected
              </strong>
            </p>
            <span>Choose a status for details.</span>
          </div>
          <div className="installation-table-frame">
            <table
              className="account-table installation-table"
              aria-label="AWS installations"
            >
              <thead>
                <tr>
                  <th scope="col">AWS account / region</th>
                  <th scope="col">GitHub account</th>
                  <th
                    scope="col"
                    title="When setup began; this is not an installation completion date."
                  >
                    Date started
                  </th>
                  <th scope="col">License type</th>
                  <th scope="col">Status</th>
                  <th scope="col">
                    <span className="sr-only">Actions</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {items.map((item) => (
                  <tr key={item.id}>
                    <td data-label="AWS account / region">
                      <div className="installation-identity">
                        <strong className="installation-name installation-account-id">
                          {item.selection
                            ? item.selection.awsAccountId
                            : item.label}
                        </strong>
                        <span className="installation-detail">
                          {item.selection
                            ? item.selection.region
                            : "AWS destination not recorded"}
                        </span>
                      </div>
                      {item.selection &&
                        item.label.trim() &&
                        item.label.trim().toLowerCase() !==
                          "aws installation" && (
                          <span className="installation-detail">
                            {item.label}
                          </span>
                        )}
                    </td>
                    <td data-label="GitHub account">
                      {item.details ? (
                        <div className="installation-identity">
                          <strong>@{item.details.github_account.login}</strong>
                          <span className="installation-detail">
                            {item.details.github_account.type === "Organization"
                              ? "Organization"
                              : "Personal account"}
                          </span>
                        </div>
                      ) : (
                        <span className="installation-detail">
                          Not reported yet
                        </span>
                      )}
                      {item.selection && (
                        <span
                          className="installation-detail"
                          title="The administrator selected during setup. Manage current administrators in your AWS dashboard."
                        >
                          Setup admin: @{item.selection.administrator.login}
                        </span>
                      )}
                    </td>
                    <td data-label="Date started">
                      <time
                        dateTime={item.created_at}
                        title={new Date(item.created_at).toLocaleString()}
                      >
                        {new Date(item.created_at).toLocaleDateString(
                          undefined,
                          { year: "numeric", month: "short", day: "numeric" },
                        )}
                      </time>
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
                    <td data-label="Status">
                      <InstallationStatusButton
                        item={item}
                        commercialStatus={commercialStatus}
                        onClick={() => setViewing(item)}
                      />
                    </td>
                    <td data-label="Actions">
                      {item.details?.installed_version && (
                        <div className="installation-version-meta">
                          <span>
                            Installed {item.details.installed_version} ·
                            Available{" "}
                            {item.details.available_version ||
                              "Open update to check"}
                          </span>
                          <small>
                            Last reported{" "}
                            {item.details.version_checked || "time unavailable"}
                          </small>
                        </div>
                      )}
                      <div className="installation-actions">
                        <InstallationLinks
                          item={item}
                          className="installation-continue"
                          label={installationAction(item, "Manage")}
                        />
                        {isDashboardURL(item.details?.lifecycle_url) && (
                          <a
                            className="installation-secondary-action"
                            href={item.details!.lifecycle_url}
                            target="_blank"
                            rel="noopener noreferrer"
                          >
                            Open update <span aria-hidden="true">↗</span>
                          </a>
                        )}
                        {/* Unfinished-setup cleanup ends once AWS reports completion. */}
                        {item.cleanup_available &&
                          item.aws_stage !== "aws_complete" && (
                            <a
                              className="installation-remove"
                              href={`/install?installation=${item.id}&step=cleanup`}
                            >
                              Clean up setup
                            </a>
                          )}
                        {(item.status === "connected" ||
                          (!item.cleanup_available &&
                            ["pending", "connection_incomplete"].includes(
                              item.status,
                            ))) && (
                          <button
                            type="button"
                            className="installation-remove installation-disconnect"
                            aria-label={`Disconnect ${installationIdentity(item)}`}
                            onClick={() => {
                              setDisconnectError("");
                              setDisconnecting(item);
                            }}
                          >
                            Disconnect
                          </button>
                        )}
                        {item.status === "disconnected" && (
                          <button
                            type="button"
                            className="installation-remove installation-disconnect"
                            aria-label={`Remove ${installationIdentity(item)}`}
                            onClick={() => {
                              setRemoveError("");
                              setRemoveConfirmed(false);
                              setRemoving(item);
                            }}
                          >
                            Remove
                          </button>
                        )}
                      </div>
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
              {commercialRelevant && (
                <a href="#accounts">
                  Manage licensed accounts <span aria-hidden="true">→</span>
                </a>
              )}
            </p>
          )}
        </section>
      ) : (
        <section className="empty-state">
          <h2>Your first installation starts here.</h2>
          <p>
            Set up MAR in your AWS account. You can leave along the way and
            continue your saved setup here.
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
                <h2 id="installation-progress-title">{viewedStatus?.label}</h2>
              </div>
              <button
                className="close"
                aria-label="Close installation details"
                onClick={() => setViewing(null)}
              >
                ×
              </button>
            </div>
            <div className="installation-dialog-body">
              {viewedStatus?.status === "blocked" && (
                <div className="notice danger">
                  <div>
                    Commercial reviews are paused.{" "}
                    <a href="#billing">Check billing</a>
                  </div>
                </div>
              )}
              {viewing.details && (
                <p>
                  Installed for{" "}
                  <strong>@{viewing.details.github_account.login}</strong> ·{" "}
                  {viewing.details.github_account.type === "Organization"
                    ? "Organization"
                    : "Personal account"}
                </p>
              )}
              {viewing.selection && (
                <dl className="installation-modal-context">
                  <div>
                    <dt>AWS account</dt>
                    <dd>{viewing.selection.awsAccountId}</dd>
                  </div>
                  <div>
                    <dt>Region</dt>
                    <dd>{viewing.selection.region}</dd>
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
              )}
              {viewing.selection && (
                <InstallationProgress
                  installation={viewing}
                  onKnown={ignoreKnownProgress}
                  onProgress={updateViewedProgress}
                  showSteps
                />
              )}
              {!(
                viewing.status === "connected" &&
                (viewing.selection || viewedStatus?.status !== "connected")
              ) &&
                !["unlinked", "pending"].includes(viewing.status) && (
                  <div
                    className={`installation-connection-detail ${viewing.status}`}
                  >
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
            </div>
            <div className="dialog-actions">
              <button onClick={() => setViewing(null)}>Close</button>
              <InstallationLinks
                item={viewing}
                className="button primary"
                label={installationAction(viewing)}
              />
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
            {commercialRelevant && (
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
            )}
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
      <dialog
        ref={disconnectModal}
        aria-labelledby="installation-disconnect-title"
        onClose={() => {
          if (!disconnectBusy) setDisconnecting(null);
        }}
        onClick={(event) => {
          if (disconnectBusy || event.target !== event.currentTarget) return;
          const bounds = event.currentTarget.getBoundingClientRect();
          if (
            event.clientX < bounds.left ||
            event.clientX > bounds.right ||
            event.clientY < bounds.top ||
            event.clientY > bounds.bottom
          )
            setDisconnecting(null);
        }}
        onCancel={(event) => {
          if (disconnectBusy) event.preventDefault();
          else setDisconnecting(null);
        }}
      >
        {disconnecting && (
          <>
            <div className="dialog-header">
              <h2 id="installation-disconnect-title">
                Disconnect{" "}
                {disconnecting.selection?.awsAccountId
                  ? `AWS account ${disconnecting.selection.awsAccountId}`
                  : disconnecting.label}
                ?
              </h2>
              <button
                className="close"
                aria-label="Close disconnect dialog"
                disabled={disconnectBusy}
                onClick={() => setDisconnecting(null)}
              >
                ×
              </button>
            </div>
            <p className="muted">
              This revokes the MAR account key for this installation so it can
              no longer authenticate licensing checks until reconnected from its
              AWS dashboard.
            </p>
            <p className="muted">
              Your AWS resources, review history, selected GitHub accounts, and
              original commercial trial dates are retained.
            </p>
            {disconnectError && (
              <div className="field-error" role="alert">
                {disconnectError}
              </div>
            )}
            <div className="dialog-actions">
              <button
                disabled={disconnectBusy}
                onClick={() => setDisconnecting(null)}
              >
                Cancel
              </button>
              <button
                className="danger-button"
                disabled={disconnectBusy}
                onClick={() => void disconnect()}
              >
                {disconnectBusy ? "Disconnecting…" : "Disconnect installation"}
              </button>
            </div>
          </>
        )}
      </dialog>
      <dialog
        ref={removeModal}
        aria-labelledby="installation-remove-title"
        onClose={() => {
          if (!removeBusy) setRemoving(null);
        }}
        onClick={(event) => {
          if (removeBusy || event.target !== event.currentTarget) return;
          const bounds = event.currentTarget.getBoundingClientRect();
          if (
            event.clientX < bounds.left ||
            event.clientX > bounds.right ||
            event.clientY < bounds.top ||
            event.clientY > bounds.bottom
          )
            setRemoving(null);
        }}
        onCancel={(event) => {
          if (removeBusy) event.preventDefault();
          else setRemoving(null);
        }}
      >
        {removing && (
          <>
            <div className="dialog-header">
              <h2 id="installation-remove-title">
                Remove{" "}
                {removing.selection?.awsAccountId
                  ? `AWS account ${removing.selection.awsAccountId}`
                  : removing.label}
                ?
              </h2>
              <button
                className="close"
                aria-label="Close remove dialog"
                disabled={removeBusy}
                onClick={() => setRemoving(null)}
              >
                ×
              </button>
            </div>
            <p className="muted">
              This removes the saved installation from MAR and frees{" "}
              {removing.selection?.awsAccountId
                ? `AWS account ${removing.selection.awsAccountId}`
                : "this AWS account"}{" "}
              for a fresh install. Only do this after deleting MAR’s stacks and
              resources in AWS.{" "}
              <a href="/docs/manage#uninstall" target="_blank" rel="noopener">
                Uninstall guide <span aria-hidden="true">↗</span>
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            </p>
            <p className="muted">
              This does not delete AWS resources. Your selected GitHub accounts,
              billing, and original commercial trial dates remain unchanged.
            </p>
            <label className="checkbox">
              <input
                type="checkbox"
                checked={removeConfirmed}
                disabled={removeBusy}
                onChange={(event) => setRemoveConfirmed(event.target.checked)}
              />
              I have removed MAR’s AWS resources for this installation.
            </label>
            {removeError && (
              <div className="field-error" role="alert">
                {removeError}
              </div>
            )}
            <div className="dialog-actions">
              <button disabled={removeBusy} onClick={() => setRemoving(null)}>
                Cancel
              </button>
              <button
                className="danger-button"
                disabled={
                  removeBusy ||
                  !removeConfirmed ||
                  removing.status !== "disconnected"
                }
                onClick={() => void removeInstallation()}
              >
                {removeBusy ? "Removing…" : "Remove installation"}
              </button>
            </div>
          </>
        )}
      </dialog>
    </>
  );
}
