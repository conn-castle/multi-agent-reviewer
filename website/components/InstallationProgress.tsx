"use client";
import { useEffect, useState } from "react";
import type {
  InstallationProgress as Progress,
  InstallationStage,
} from "../lib/installation-status";
import type { ContinuingInstallation } from "./InstallationContinue";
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
    next: "Sign in to your AWS dashboard with the approved administrator, then choose Complete installation.",
  },
  completing: {
    step: 2,
    title: "Installing review infrastructure",
    next: "Keep your existing setup. MAR is completing the AWS resources behind your dashboard.",
  },
  aws_complete: {
    step: 3,
    title: "AWS installation complete",
    next: "Continue in your AWS dashboard to connect review providers, configure the agents and connect your MAR account. AWS completion alone does not confirm these steps are finished.",
  },
  needs_attention: {
    step: null,
    title: "Installation needs attention",
    next: "Open Outputs → ContinueSetup in your existing AWS setup stack. Read the recovery action and choose Resume after correcting the problem. Keep existing stacks and data.",
  },
};
// Guide-only action and timing per reported stage. Timing is limited to what
// is known: the AWS reporter sends about once a minute; phase durations vary
// and have no measured estimate. The guide handles how to reach each page.
const reporting =
  "AWS reports progress about once a minute. How long this step takes varies.";
const guidance: Record<InstallationStage, { action: string; next: string }> = {
  setup_started: {
    action: "None. AWS is preparing your installation.",
    next: `${reporting} Next, AWS verifies the administrator and installs your dashboard.`,
  },
  installing: {
    action:
      "None. AWS is verifying the administrator and installing your dashboard.",
    next: `${reporting} Next, your private setup page becomes ready for connecting GitHub.`,
  },
  github_setup: {
    action: "Connect GitHub on your private AWS setup page.",
    next: "Setup waits for you to connect GitHub there.",
  },
  github_connecting: {
    action: "Finish any GitHub prompts on your private AWS setup page.",
    next: "This page moves on when AWS reports that GitHub is connected.",
  },
  confirm_installation: {
    action:
      "Sign in to your private AWS setup page as the approved administrator and choose Complete installation.",
    next: "AWS finishes the installation after you choose Complete installation.",
  },
  completing: {
    action: "None. AWS is installing the review infrastructure.",
    next: reporting,
  },
  aws_complete: {
    action:
      "In your AWS dashboard, connect review providers, choose agents and connect your MAR account.",
    next: "AWS installation is finished. These remaining steps are yours and aren’t tracked here.",
  },
  needs_attention: {
    action:
      "Open the setup stack’s Outputs → ContinueSetup, read the recovery action, fix the problem and choose Resume.",
    next: "Installation stays paused until you resume it.",
  },
};

// The seven normal phases the customer's AWS reporter can send, in order.
// needs_attention is not a milestone: it pauses progress at an unknown point,
// and AWS completion does not confirm provider or account setup.
const milestones: [InstallationStage, string][] = [
  ["setup_started", "Setup started"],
  ["installing", "Installing in AWS"],
  ["github_setup", "Ready for GitHub"],
  ["github_connecting", "Connecting GitHub"],
  ["confirm_installation", "GitHub connected"],
  ["completing", "Finishing installation"],
  ["aws_complete", "AWS install complete"],
];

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

// Derived only from the latest canonical report; there is no stored history.
// historical marks a stale or unrefreshed report as last known, not current.
export function AwsTimeline({
  stage,
  historical = false,
}: {
  stage: InstallationStage | null;
  historical?: boolean;
}) {
  const reached = stage ? milestones.findIndex(([key]) => key === stage) : -1;
  return (
    <ol className="aws-timeline" aria-label="AWS installation progress">
      {milestones.map(([key, label], index) => {
        const done =
          index < reached || (index === reached && key === "aws_complete");
        const current = index === reached && !done;
        const state = done
          ? "Complete"
          : current
            ? historical
              ? "Last reported"
              : "In progress"
            : stage === "needs_attention"
              ? "Not confirmed"
              : "Upcoming";
        return (
          <li
            key={key}
            className={
              done
                ? "complete"
                : current
                  ? historical
                    ? "historical"
                    : "current"
                  : ""
            }
            aria-current={current && !historical ? "step" : undefined}
          >
            <span className="aws-timeline-dot" aria-hidden="true" />
            <span className="aws-timeline-label">{label}</span>
            <span className={current ? "aws-timeline-state" : "sr-only"}>
              {state}
            </span>
          </li>
        );
      })}
    </ol>
  );
}

export default function InstallationProgress({
  installation,
  onKnown,
  showSteps = false,
  timeline = false,
  onUpdate,
}: {
  installation: ContinuingInstallation;
  onKnown: (known: boolean) => void;
  showSteps?: boolean;
  // The guide's AWS phase timeline (the account view keeps its own steps).
  timeline?: boolean;
  // Each refresh: the latest report with MAR's clock, or nulls after a
  // failed refresh.
  onUpdate?: (progress: Progress | null, clock: ServerClock | null) => void;
}) {
  const [progress, setProgress] = useState<Progress | null>(null),
    [error, setError] = useState(false),
    [checked, setChecked] = useState(false),
    [clock, setClock] = useState<ServerClock | null>(null);
  const [supported, setSupported] = useState<boolean | null>(null);
  useEffect(() => {
    let current = true;
    let terminal = false;
    let timer: ReturnType<typeof setTimeout>;
    let controller: AbortController | undefined;
    async function load() {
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
            typeof value.supported === "boolean" &&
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
          terminal =
            !value.supported || value.progress?.stage === "aws_complete";
          setSupported(value.supported);
          setProgress(value.supported ? value.progress : null);
          setError(false);
          setChecked(true);
          setClock(clock);
          if (value.supported && value.progress) onKnown(true);
          onUpdate?.(value.supported ? value.progress : null, clock);
        }
      } catch {
        if (current) {
          setError(true);
          setChecked(true);
          onUpdate?.(null, null);
        }
      } finally {
        clearTimeout(timeout);
        if (current && !terminal) timer = setTimeout(load, 15000);
      }
    }
    void load();
    return () => {
      current = false;
      clearTimeout(timer);
      controller?.abort();
    };
  }, [installation.id, onKnown, onUpdate]);
  // Judged when each report arrives, by MAR's clock at that response.
  const stale =
    progress &&
    clock &&
    progress.stage !== "aws_complete" &&
    clock.server - Date.parse(progress.received_at) > 180000;
  const status = progress ? stages[progress.stage] : null;
  const reportedStep = status?.step ?? null;
  const historical = Boolean(error || stale);
  const steps = [
    "Prepare AWS",
    "Connect GitHub",
    "Finish AWS installation",
    "Set up providers & agents",
    "Link MAR account",
  ];

  return (
    <>
      {timeline && supported !== false && (
        <AwsTimeline stage={progress?.stage ?? null} historical={historical} />
      )}
      {showSteps && (
        <ol
          className="installation-progress-steps"
          aria-label="Installation steps"
        >
          {steps.map((title, index) => {
            const complete =
              (index < 3 && reportedStep !== null && index < reportedStep) ||
              (index === 4 && installation.status === "connected");
            const current =
              (index < 3 && reportedStep === index && !historical) ||
              (index === 4 &&
                ["pending", "connection_incomplete"].includes(
                  installation.status,
                ));
            let state = "";
            if (complete)
              state =
                historical && index < 3 ? "Last reported complete" : "Complete";
            else if (current)
              state = index === 4 ? "Connecting" : "Current step";
            else if (index < 3 && reportedStep !== null)
              state =
                historical && index === reportedStep
                  ? "Last reported step"
                  : "Upcoming";
            else if (index === 4)
              state =
                installation.status === "disconnected"
                  ? "Disconnected"
                  : "Not connected";
            else if (index === 3) state = "In AWS dashboard";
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
        aria-live="polite"
        aria-atomic="true"
      >
        {showSteps && (
          <span className="installation-next-label">Your next step</span>
        )}
        <h2>
          {supported === false
            ? "Live progress isn’t available for this release"
            : error
              ? "Automatic status is unavailable"
              : stale
                ? "Waiting for a fresh AWS update"
                : (status?.title ??
                  (checked
                    ? "Waiting for AWS to report setup"
                    : "Checking installation status…"))}
        </h2>
        {timeline &&
        supported !== false &&
        !error &&
        !stale &&
        (status || checked) ? (
          // The guide states the user's action and what happens next; stale,
          // failed and unsupported states keep their own explanations.
          <dl className="installation-guidance">
            <div>
              <dt>Your action</dt>
              <dd className="installation-action">
                <ActionIcon />
                {status
                  ? guidance[progress!.stage].action
                  : "If you haven’t yet, finish approving the stack in AWS and choose Create stack. Then return here for progress."}
              </dd>
            </div>
            <div>
              <dt>What happens next</dt>
              <dd>
                {status
                  ? guidance[progress!.stage].next
                  : "AWS starts reporting after the stack is created, about once a minute. No report has arrived yet, so this page can’t confirm that setup has started."}
              </dd>
            </div>
          </dl>
        ) : (
          <p>
            {supported === false
              ? `This installation uses an older release without automatic progress reporting.${showSteps ? " The steps above show the setup path." : ""} Open the existing setup stack’s Outputs → ContinueSetup for its current status and next action.`
              : error
                ? "We could not refresh installation status. Updates will retry automatically; your AWS installation continues independently. Open ContinueSetup for current progress."
                : stale
                  ? "The last report is more than three minutes old. Check ContinueSetup for the current state; a delayed update does not mean installation failed."
                  : (status?.next ??
                    "After you approve stack creation in AWS, updates appear here once AWS begins reporting. No report has arrived yet, so this page cannot confirm that AWS setup has started.")}
          </p>
        )}
        {progress && (
          <p className="quiet-note">
            Last reported: {status?.title} ·{" "}
            <time dateTime={progress.observed_at}>
              {new Date(progress.observed_at).toLocaleString()}
            </time>
          </p>
        )}
      </section>
    </>
  );
}
