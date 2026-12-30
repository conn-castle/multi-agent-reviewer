"use client";
import {
  isDashboardURL,
  isInstalledGitHubAccount,
  type InstallationDetails,
} from "../lib/installation-details";
import { useCallback, useEffect, useState } from "react";
import type {
  InstallationStage,
  InstallationProgress as ProgressReport,
} from "../lib/installation-status";
import type { BillingSummary } from "../lib/stripe-types";
import AccountDialog from "./AccountDialog";
import { requestJSON } from "../lib/client-response";
import InstallationProgress, {
  installationAction,
} from "./InstallationProgress";
import InstallationUse from "./InstallationUse";
import {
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
  const value = await requestJSON(
    "/api/account/installations",
    undefined,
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
function installationName(item: Installation) {
  return item.selection?.awsAccountId
    ? `AWS account ${item.selection.awsAccountId}`
    : item.label;
}
export function installationIdentity(item: Installation) {
  const name = installationName(item);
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

const mutationMessages = {
  use: {
    submit: "Save license type",
    pending: "Saving…",
    recovery: "The license change could not be confirmed.",
    retry:
      "We also couldn’t check the saved license. Your selection is retained; try saving again shortly.",
    notice: null,
  },
  disconnect: {
    submit: "Disconnect installation",
    pending: "Disconnecting…",
    recovery: "Disconnecting this installation could not be confirmed.",
    retry:
      "We also couldn’t check the saved installation status. Try disconnecting again shortly.",
    notice:
      "Installation disconnected. Reconnect anytime from its AWS dashboard.",
  },
  remove: {
    submit: "Remove installation",
    pending: "Removing…",
    recovery: "Removing this installation could not be confirmed.",
    retry:
      "We also couldn’t check the saved installation status. Try removing it again shortly.",
    notice:
      "Installation removed from MAR. You can now install MAR in that AWS account again.",
  },
};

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
    [mutationError, setMutationError] = useState(""),
    [busy, setBusy] = useState(false);
  const [mutation, setMutation] = useState<{
    action: keyof typeof mutationMessages;
    item: Installation;
  } | null>(null);
  const action = mutation?.action;
  const selected = mutation?.item;
  const editing = action === "use";
  const removing = action === "remove";
  const [use, setUse] = useState(""),
    [confirmed, setConfirmed] = useState(false);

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

  function closeMutation() {
    setMutationError("");
    setConfirmed(false);
    setMutation(null);
  }

  const disabled =
    busy ||
    (editing && (!use || (use === "noncommercial" && !confirmed))) ||
    (removing && (!confirmed || selected?.status !== "disconnected"));

  async function mutate() {
    if (!mutation || disabled) return;
    const { action, item } = mutation;
    const { recovery, retry, notice } = mutationMessages[action];
    function complete() {
      closeMutation();
      if (notice) onNotice?.(notice);
    }

    setBusy(true);
    setMutationError("");
    try {
      const value = await requestJSON(
        `/api/account/installations/${action}`,
        {
          installation_id: item.id,
          confirmed: true,
          revision: action === "disconnect" ? undefined : item.revision,
          use: action === "use" ? use : undefined,
        },
        recovery,
        validInstallations,
      );
      setItems(value.installations);
      onChange?.(value.installations);
      complete();
    } catch (failure) {
      const reason = failure instanceof Error ? failure.message : recovery;
      let saved: Installation[];
      try {
        saved = await readInstallations();
      } catch {
        setMutationError(`${reason} ${retry}`);
        return;
      }
      setItems(saved);
      onChange?.(saved);
      const current = saved.find((entry) => entry.id === item.id);
      if (!current) {
        if (action === "remove") complete();
        else
          setMutationError(
            `${reason} This installation is no longer listed for your account. Close this dialog to review your installations.`,
          );
        return;
      }
      if (
        (action === "disconnect" && current.status === "disconnected") ||
        (action === "use" && current.use === use)
      ) {
        complete();
        return;
      }

      setMutation({ action, item: current });
      const status = installationStatus(current.status, current.aws_stage);
      if (action === "use") {
        setMutationError(
          `${reason} We checked your saved license: ${current.use === "commercial" ? "Commercial" : "Non-commercial"}. Your selection is retained; try saving again.`,
        );
      } else if (action === "disconnect") {
        setMutationError(
          `${reason} We checked your saved installation: its status is still ${status}. Try disconnecting again.`,
        );
      } else if (current.status !== "disconnected") {
        setMutationError(
          `${reason} We checked your saved installation: its status is now ${status}. Close this dialog and disconnect it before removing.`,
        );
      } else {
        setMutationError(
          `${reason} We checked your saved installation: it is still Disconnected. Try removing it again.`,
        );
      }
    } finally {
      setBusy(false);
    }
  }

  function renderConnectionAction(item: Installation) {
    const remove = item.status === "disconnected";
    const disconnect =
      item.status === "connected" ||
      (!item.cleanup_available &&
        ["pending", "connection_incomplete"].includes(item.status));
    if (!remove && !disconnect) return null;
    const label = remove ? "Remove" : "Disconnect";
    return (
      <button
        type="button"
        className="installation-remove installation-disconnect"
        aria-label={`${label} ${installationIdentity(item)}`}
        onClick={() =>
          setMutation({ action: remove ? "remove" : "disconnect", item })
        }
      >
        {label}
      </button>
    );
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
                            setUse(item.use ?? "");
                            setMutation({ action: "use", item });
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
                        {renderConnectionAction(item)}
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
      <AccountDialog
        open={!!viewing}
        titleId="installation-progress-title"
        title={viewedStatus?.label}
        className="installation-progress-dialog"
        eyebrow={
          <span className="installation-dialog-eyebrow">
            Installation details
          </span>
        }
        closeLabel="Close installation details"
        onDismiss={() => setViewing(null)}
        dismissOnBackdrop
      >
        {viewing && (
          <>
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
      </AccountDialog>
      <AccountDialog
        open={!!selected}
        titleId={`installation-${editing || !action ? "dialog" : action}-title`}
        title={
          selected &&
          (editing
            ? `License type for ${installationName(selected)}`
            : `${removing ? "Remove" : "Disconnect"} ${installationName(selected)}?`)
        }
        closeLabel={editing || !action ? undefined : `Close ${action} dialog`}
        busy={busy}
        onDismiss={closeMutation}
        dismissOnBackdrop
      >
        {mutation && (
          <>
            {editing ? (
              <>
                <p>
                  This changes only this installation. Other installations,
                  selected GitHub accounts and the original commercial trial are
                  retained.
                </p>
                {commercialRelevant && (
                  <p className="installation-seat-management">
                    Commercial seats are shared across your installations.{" "}
                    <a
                      href="/account#accounts"
                      onClick={(event) => {
                        if (busy) event.preventDefault();
                        else closeMutation();
                      }}
                      aria-disabled={busy || undefined}
                    >
                      Manage licensed accounts →
                    </a>
                  </p>
                )}
                <InstallationUse
                  use={use}
                  setUse={setUse}
                  confirmed={confirmed}
                  setConfirmed={setConfirmed}
                  editing
                  disabled={busy}
                />
              </>
            ) : removing ? (
              <>
                <p className="muted">
                  This removes the saved installation from MAR and frees{" "}
                  {mutation.item.selection?.awsAccountId
                    ? `AWS account ${mutation.item.selection.awsAccountId}`
                    : "this AWS account"}{" "}
                  for a fresh install. Only do this after deleting MAR’s stacks
                  and resources in AWS.{" "}
                  <a
                    href="/docs/manage#uninstall"
                    target="_blank"
                    rel="noopener"
                  >
                    Uninstall guide <span aria-hidden="true">↗</span>
                    <span className="sr-only"> (opens in a new tab)</span>
                  </a>
                </p>
                <p className="muted">
                  This does not delete AWS resources. Your selected GitHub
                  accounts, billing, and original commercial trial dates remain
                  unchanged.
                </p>
                <label className="checkbox">
                  <input
                    type="checkbox"
                    checked={confirmed}
                    disabled={busy}
                    onChange={(event) => setConfirmed(event.target.checked)}
                  />
                  I have removed MAR’s AWS resources for this installation.
                </label>
              </>
            ) : (
              <>
                <p className="muted">
                  This revokes the MAR account key for this installation so it
                  can no longer authenticate licensing checks until reconnected
                  from its AWS dashboard.
                </p>
                <p className="muted">
                  Your AWS resources, review history, selected GitHub accounts,
                  and original commercial trial dates are retained.
                </p>
              </>
            )}
            {mutationError &&
              (editing ? (
                <p role="alert">{mutationError}</p>
              ) : (
                <div className="field-error" role="alert">
                  {mutationError}
                </div>
              ))}
            <div className="dialog-actions">
              <button disabled={busy} onClick={closeMutation}>
                Cancel
              </button>
              <button
                className={editing ? "primary" : "danger-button"}
                disabled={disabled}
                onClick={() => void mutate()}
              >
                {mutationMessages[mutation.action][busy ? "pending" : "submit"]}
              </button>
            </div>
          </>
        )}
      </AccountDialog>
    </>
  );
}
