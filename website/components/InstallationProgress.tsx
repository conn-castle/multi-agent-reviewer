"use client";
import { useCallback, useEffect, useRef, useState } from "react";
import type {
  InstallationProgress as Progress,
  InstallationStage,
} from "../lib/installation-status";
import type { Installation as ContinuingInstallation } from "./Installations";
import { readJSONResponse } from "../lib/client-response";

// MAR's clock at a progress response, advanced by the larger of this page's
// monotonic and wall-clock elapsed time since then. Only local differences are
// used, so a constant device-clock offset cancels. A backward clock change
// cannot shorten monotonic elapsed time, and OS sleep (which can pause the
// monotonic clock) or a forward change only ages reports and sealed deadlines
// until the next MAR response resamples the clock.
export type ServerClock = { server: number; at: number; wall: number };
export const serverNow = (clock: ServerClock) =>
  clock.server +
  Math.max(0, performance.now() - clock.at, Date.now() - clock.wall);
export const installationSteps = [
  "Prepare AWS",
  "Connect GitHub",
  "Finish setup",
];

const stages: Record<
  InstallationStage,
  { title: string; next: string; step: number | null }
> = {
  setup_started: {
    step: 0,
    title: "AWS setup has started",
    next: "AWS is preparing your installation. This page updates automatically.",
  },
  installing: {
    step: 0,
    title: "AWS setup is running",
    next: "AWS is verifying the administrator and installing your dashboard endpoints. This status updates automatically.",
  },
  github_setup: {
    step: 1,
    title: "Ready to connect GitHub",
    next: "AWS has prepared your private setup page for connecting GitHub.",
  },
  github_connecting: {
    step: 1,
    title: "GitHub setup is running",
    next: "Continue in your protected AWS setup page. GitHub credentials stay in your AWS account.",
  },
  confirm_installation: {
    step: 2,
    title: "GitHub is connected",
    next: "Sign in to your AWS dashboard with the approved administrator and finish setup there.",
  },
  completing: {
    step: 2,
    title: "Installing review infrastructure",
    next: "Keep your existing setup. MAR is completing the AWS resources behind your dashboard.",
  },
  aws_complete: {
    step: 3,
    title: "AWS installation complete",
    next: "Your AWS resources, GitHub connection and MAR account link are ready. Continue to your workspace to connect the required review providers.",
  },
  needs_attention: {
    step: null,
    title: "Installation needs attention",
    next: "Choose Continue setup below to see the recovery action in AWS. Resume after correcting the problem; keep your existing stacks and data.",
  },
};
// Marks the user's action; the adjacent text carries the meaning.
export function ActionIcon() {
  return (
    <svg
      viewBox="0 0 24 24"
      width="22"
      height="22"
      aria-hidden="true"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d="m9 9 11 4.5-4.6 1.1-1.1 4.6zM7.6 2.6l.8 2.9M2.6 7.6l2.9.8M13.6 4.1l-2 2M6.1 11.6l-2 2" />
    </svg>
  );
}

export type ProgressState = {
  progress: Progress | null;
  error: boolean;
  checked: boolean;
  clock: ServerClock | null;
  refreshing: boolean;
  // A report older than three minutes by MAR's clock (AWS completion is
  // durable and never stale).
  stale: boolean;
  // When the latest reported phase was first observed, for estimates.
  phaseStartedAt: number | null;
  refresh: () => void;
};

// Polls MAR every `interval` ms (and on demand) until AWS completion, pausing while the tab is hidden and checking again as
// soon as it is visible. `pause` stops automatic checks while a completed
// wizard step awaits Continue; manual refresh still works. Each result, or a
// failure, is passed to onUpdate.
export function useInstallationProgress(
  installation: ContinuingInstallation,
  onUpdate?: (progress: Progress | null, clock: ServerClock | null) => void,
  onKnown?: (known: boolean) => void,
  interval = 15000,
  pause = false,
): ProgressState {
  const [progress, setProgress] = useState<Progress | null>(null),
    [error, setError] = useState(false),
    [checked, setChecked] = useState(false),
    [clock, setClock] = useState<ServerClock | null>(null),
    [refreshing, setRefreshing] = useState(false),
    [refreshKey, setRefreshKey] = useState(0);
  // A completed wizard step waits for Continue. Read the latest pause state
  // without restarting the effect and issuing another automatic request.
  const paused = useRef(pause);
  paused.current = pause;
  const phaseStart = useRef<{
    stage: string;
    at: number;
    installation: string;
  } | null>(null);
  useEffect(() => {
    let current = true;
    let terminal = false;
    let loading = false;
    let hidden = document.visibilityState === "hidden";
    let timer: ReturnType<typeof setTimeout>;
    let controller: AbortController | undefined;
    const tick = () => {
      // Paused checks resume on the next interval after the pause ends.
      if (paused.current) timer = setTimeout(tick, interval);
      else if (document.visibilityState === "hidden") hidden = true;
      else void load();
    };
    // Coming back to the tab (for example from AWS or GitHub) checks at
    // once, whether or not a timer ran while it was hidden.
    const visible = () => {
      if (document.visibilityState === "hidden") {
        hidden = true;
        return;
      }
      if (!hidden) return;
      hidden = false;
      // A check in flight already reports the current state.
      if (terminal || loading || paused.current) return;
      clearTimeout(timer);
      void load();
    };
    document.addEventListener("visibilitychange", visible);
    async function load() {
      loading = true;
      setRefreshing(true);
      controller = new AbortController();
      const timeout = setTimeout(() => controller?.abort(), 10000);
      try {
        const response = await fetch(
          `/api/account/installations/${installation.id}/progress`,
          {
            credentials: "same-origin",
            cache: "no-store",
            signal: controller.signal,
          },
        );
        const value = await readJSONResponse(
          response,
          "Installation status is unavailable.",
          (value) =>
            typeof value.server_time === "string" &&
            Number.isFinite(Date.parse(value.server_time)) &&
            (value.progress === null ||
              (value.progress &&
                Object.hasOwn(stages, value.progress.stage) &&
                Number.isSafeInteger(value.progress.sequence) &&
                value.progress.sequence > 0 &&
                typeof value.progress.observed_at === "string" &&
                Number.isFinite(Date.parse(value.progress.observed_at)) &&
                typeof value.progress.received_at === "string" &&
                Number.isFinite(Date.parse(value.progress.received_at)) &&
                (value.progress.handoff === undefined ||
                  typeof value.progress.handoff === "string"))),
        );
        if (current) {
          const clock = {
            server: Date.parse(value.server_time),
            at: performance.now(),
            wall: Date.now(),
          };
          terminal = value.progress?.stage === "aws_complete";
          if (
            value.progress &&
            (phaseStart.current?.stage !== value.progress.stage ||
              phaseStart.current?.installation !== installation.id)
          )
            phaseStart.current = {
              stage: value.progress.stage,
              at: Date.parse(value.progress.observed_at),
              installation: installation.id,
            };
          setProgress(value.progress);
          setError(false);
          setChecked(true);
          setClock(clock);
          if (value.progress) onKnown?.(true);
          onUpdate?.(value.progress, clock);
        }
      } catch {
        if (current) {
          setError(true);
          setChecked(true);
          onUpdate?.(null, null);
        }
      } finally {
        clearTimeout(timeout);
        loading = false;
        if (current) {
          setRefreshing(false);
          if (!terminal) timer = setTimeout(tick, interval);
        }
      }
    }
    void load();
    return () => {
      current = false;
      clearTimeout(timer);
      controller?.abort();
      document.removeEventListener("visibilitychange", visible);
    };
  }, [installation.id, onKnown, onUpdate, refreshKey, interval]);
  // Judged when each report arrives, by MAR's clock at that response.
  const stale = Boolean(
    progress &&
    clock &&
    progress.stage !== "aws_complete" &&
    clock.server - Date.parse(progress.received_at) > 180000,
  );
  return {
    progress,
    error,
    checked,
    clock,
    refreshing,
    stale,
    phaseStartedAt:
      progress && phaseStart.current?.installation === installation.id
        ? phaseStart.current.at
        : null,
    refresh: useCallback(() => setRefreshKey((value) => value + 1), []),
  };
}

export default function InstallationProgress({
  installation,
  onKnown,
  showSteps = false,
}: {
  installation: ContinuingInstallation;
  onKnown: (known: boolean) => void;
  showSteps?: boolean;
}) {
  const { progress, error, checked, clock, refreshing, stale, refresh } =
    useInstallationProgress(installation, undefined, onKnown);
  const status = progress ? stages[progress.stage] : null;
  const reportedStep = status?.step ?? null;
  const historical = Boolean(error || stale);
  const done = reportedStep ?? 0;
  const currentStep =
    progress?.stage === "github_setup"
      ? 0
      : progress?.stage === "confirm_installation"
        ? 1
        : reportedStep === null
          ? -1
          : Math.min(reportedStep, 2);
  const actionLabel = ["unlinked", "pending", "connection_incomplete"].includes(
    installation.status,
  )
    ? "Continue setup"
    : "Manage installation";

  return (
    <>
      {showSteps && (
        <ol
          className="installation-progress-steps"
          aria-label="Installation steps"
        >
          {installationSteps.map((title, index) => {
            const complete = index < done;
            const current =
              index === currentStep && !historical && reportedStep !== 3;
            const state =
              currentStep < 0
                ? "Not confirmed"
                : complete
                  ? historical
                    ? "Last reported complete"
                    : "Complete"
                  : historical
                    ? index === currentStep
                      ? "Last reported step"
                      : "Up next"
                    : current
                      ? "In progress"
                      : currentStep < 0
                        ? "Not confirmed"
                        : "Up next";
            return (
              <li
                key={title}
                className={complete ? "complete" : current ? "current" : ""}
                aria-current={current ? "step" : undefined}
              >
                <span className="installation-step-circle" aria-hidden="true">
                  {complete ? "✓" : index + 1}
                </span>
                <div>
                  <h3>{title}</h3>
                  {state && (
                    <span className="installation-step-status">{state}</span>
                  )}
                </div>
              </li>
            );
          })}
        </ol>
      )}
      <section
        className="notice installation-live-progress"
        aria-label="Installation status"
      >
        {showSteps && (
          <span className="installation-next-label">Your next step</span>
        )}
        <h2 aria-live="polite" aria-atomic="true">
          {!error &&
            progress &&
            progress.stage !== "aws_complete" &&
            ![
              "github_setup",
              "github_connecting",
              "confirm_installation",
              "needs_attention",
            ].includes(progress?.stage ?? "") && (
              <span className="installation-spinner" aria-hidden="true" />
            )}
          {error
            ? "Automatic status is unavailable"
            : stale
              ? "Waiting for a fresh AWS update"
              : (status?.title ??
                (checked
                  ? "Waiting for AWS to report setup"
                  : "Checking installation status…"))}
        </h2>
        <p>
          {error
            ? `We could not refresh installation status. Updates will retry automatically; your AWS installation continues independently. Choose ${actionLabel} below to check it in AWS.`
            : stale
              ? `The last report is more than three minutes old. Choose ${actionLabel} below to check the current state in AWS. A delayed update does not mean installation failed.`
              : (status?.next ??
                "After you approve stack creation in AWS, updates appear here once AWS begins reporting. No report has arrived yet, so this page cannot confirm that AWS setup has started.")}
        </p>
        <RefreshStatus
          refreshing={refreshing}
          clock={clock}
          automatic={progress?.stage !== "aws_complete"}
          onRefresh={refresh}
        />
        {progress && (
          <p className="quiet-note">
            Last reported: {status?.title} ·{" "}
            <time dateTime={progress.observed_at}>
              {new Date(progress.observed_at).toLocaleString()}
            </time>
          </p>
        )}
      </section>
      {showSteps && (
        <section
          className="installation-follow-up"
          aria-label="After AWS installation"
        >
          <h3>After AWS installation</h3>
          <p>
            Connect the required review providers and check your agents in the
            AWS dashboard.
          </p>
          <p>
            MAR account:{" "}
            <strong>
              {installation.status === "connected"
                ? "Connected"
                : installation.status === "disconnected"
                  ? "Disconnected"
                  : installation.status === "pending"
                    ? "Connection in progress"
                    : installation.status === "connection_incomplete"
                      ? "Connection incomplete"
                      : installation.status === "unlinked"
                        ? "Links automatically during Finish setup"
                        : "Not connected"}
            </strong>
          </p>
        </section>
      )}
    </>
  );
}

// The latest check time and a manual refresh, shared by every status view.
export function RefreshStatus({
  refreshing,
  clock,
  automatic,
  onRefresh,
}: {
  refreshing: boolean;
  clock: ServerClock | null;
  automatic: boolean;
  onRefresh: () => void;
}) {
  return (
    <div className="installation-refresh">
      <span className="quiet-note" aria-live="off">
        {clock
          ? `Checked ${new Date(clock.server).toLocaleTimeString()}`
          : "Waiting for a status check"}
        {automatic && " · Updates automatically"}
      </span>
      <button
        className="journey-text-button"
        type="button"
        aria-disabled={refreshing}
        onClick={() => {
          if (!refreshing) onRefresh();
        }}
      >
        <span aria-hidden="true">↻</span> Refresh status
      </button>
    </div>
  );
}

// Measured from the 2026-10-20 live installation's canonical progress
// history (onboarding-repair live evidence): starting → verifying the
// administrator took 5.27 s, and verifying → connect_github 159.52 s, rounded to
// 6 s and 160 s. Budget = measured time × 1.5. This is estimated elapsed time,
// never AWS completion or a promise. Before AWS reports, the stack-creation time
// is unknown (the installation record predates the user's AWS approval), so no
// estimate is shown; other stages are unmeasured and show only what is being
// waited for.
export function StepEstimate({
  stage,
  started,
  clock,
  label,
}: {
  stage: string;
  started: number | null;
  clock: ServerClock | null;
  label: string;
}) {
  const [, tick] = useState(0);
  const measured =
    stage === "setup_started" ? 6 : stage === "installing" ? 160 : null;
  const estimated = Boolean(
    measured && clock && started && Number.isFinite(started),
  );
  useEffect(() => {
    if (!estimated) return;
    const timer = setInterval(() => tick((value) => value + 1), 1000);
    return () => clearInterval(timer);
  }, [estimated]);
  if (!estimated)
    return (
      <div className="journey-wait">
        <div className="journey-wait-label">
          <span>{label}</span>
        </div>
      </div>
    );
  const elapsed = Math.max(0, (serverNow(clock!) - started!) / 1000);
  const budget = measured! * 1.5;
  const ratio =
    elapsed <= measured! * 0.75
      ? elapsed / measured!
      : 0.75 +
        0.23 *
          Math.min(
            1,
            (elapsed - measured! * 0.75) / (budget - measured! * 0.75),
          );
  const remaining = Math.max(0, Math.ceil(budget - elapsed));
  const remainingLabel =
    remaining > 60
      ? `About ${Math.ceil(remaining / 60)} min remaining`
      : `About ${Math.max(10, Math.ceil(remaining / 10) * 10)} sec remaining`;
  return (
    <div className="journey-wait">
      <div className="journey-wait-label">
        <span>{label}</span>
        <span>
          {remaining > 0
            ? remainingLabel
            : "Taking longer than estimated · Still checking AWS"}
        </span>
      </div>
      <div
        className="journey-bar"
        role="progressbar"
        aria-label={label}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(Math.min(0.98, ratio) * 100)}
        aria-valuetext="Time estimate only; waiting for AWS confirmation"
      >
        <span style={{ width: `${Math.min(0.98, ratio) * 100}%` }} />
      </div>
    </div>
  );
}

export function WaitIcon() {
  return (
    <svg
      viewBox="0 0 24 24"
      width="22"
      height="22"
      aria-hidden="true"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.8"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d="M6 3h12M6 21h12M7 3v4l10 10v4M17 3v4L7 17v4M8 7h8M8 17h8" />
    </svg>
  );
}
