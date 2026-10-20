"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import InstallationProgress, {
  ActionIcon,
  AwsTimeline,
  serverNow,
  type ServerClock,
} from "./InstallationProgress";
import type { ContinuingInstallation } from "./InstallationContinue";
import type { InstallationProgress as Progress } from "../lib/installation-status";
import { awsSetupConsoleURL } from "../lib/installation-selection";
import {
  openSetupHandoff,
  readLaunch,
  saveLaunch,
  type SetupTicket,
} from "../lib/setup-handoff";

// Step 2 is the AWS guide before AWS opens. A launched installation keeps the
// same guide (3 is the restored launch value), with live status beside it.
export type WizardStep = 2 | 3;
export type WizardContext = {
  accountId: string;
  region: string;
  admin: string;
  mode: "console" | "sso";
  portalHost?: string;
};

// The overall onboarding stages shared by the details form, this AWS guide
// and the private AWS setup page. The guide belongs to the first stage.
export function OnboardingHeader() {
  return (
    <>
      <a className="back" href="/">
        ← Back to home
      </a>
      <nav className="install-steps" aria-label="Setup steps">
        <strong aria-current="step">1 · Install in AWS</strong>
        <span>2 · Connect accounts</span>
        <span>3 · Try a review</span>
      </nav>
    </>
  );
}

export default function InstallationWizard({
  step,
  context,
  onEdit,
  onOpenAWS,
  pending = false,
  error,
  handoffURL,
  popupBlocked = false,
  approvalExpired = false,
  onReopen,
  installation,
}: {
  step: WizardStep;
  context: WizardContext;
  onEdit?: () => void;
  onOpenAWS?: () => void;
  pending?: boolean;
  error?: React.ReactNode;
  handoffURL?: string;
  popupBlocked?: boolean;
  approvalExpired?: boolean;
  onReopen?: () => void;
  installation?: ContinuingInstallation;
}) {
  const heading = useRef<HTMLHeadingElement>(null);
  // Focus once when the guide opens; later status changes keep the reader's
  // place instead of jumping back to the heading.
  useEffect(() => {
    heading.current?.focus();
  }, []);
  const launched = step !== 2 && Boolean(installation);
  const locked = launched || pending;
  const footer = (ready: boolean, proceed?: () => void) => (
    <div className="install-wizard-actions install-wizard-footer">
      <span className="install-back">
        <button
          className="button secondary"
          aria-disabled={locked || undefined}
          aria-describedby={locked ? "install-back-reason" : undefined}
          onClick={locked ? undefined : onEdit}
        >
          Back
        </button>
        {locked && (
          <span role="tooltip" id="install-back-reason">
            {pending
              ? "Your installation is being prepared with these details."
              : "These details are reserved for the AWS approval opened from this page, so they can’t be edited here."}
          </span>
        )}
      </span>
      <button
        className="button"
        disabled={!ready}
        aria-describedby={ready ? undefined : "install-continue-note"}
        onClick={proceed}
      >
        Continue
      </button>
    </div>
  );
  return (
    <section
      className="setup installation-setup install-wizard"
      aria-labelledby="wizard-title"
    >
      <OnboardingHeader />
      <dl className="install-wizard-context" aria-label="Installation details">
        <div>
          <dt>AWS account</dt>
          <dd>{context.accountId || "Not recorded"}</dd>
        </div>
        <div>
          <dt>Region</dt>
          <dd>{context.region}</dd>
        </div>
        <div>
          <dt>GitHub administrator</dt>
          <dd>@{context.admin}</dd>
        </div>
        <div>
          <dt>AWS sign-in</dt>
          <dd>
            {context.mode === "sso"
              ? "IAM Identity Center (SSO)"
              : "AWS console"}
          </dd>
        </div>
      </dl>
      <div className="install-wizard-panel install-guide-layout">
        <div className="install-guide-instructions">
          <h1 id="wizard-title" tabIndex={-1} ref={heading}>
            Approve MAR in your AWS account.
          </h1>
          <ol className="install-guide-steps">
            <li>
              {context.mode === "sso" ? (
                <>
                  Sign in through your access portal
                  {context.portalHost ? ` (${context.portalHost})` : ""}, then
                  choose account <strong>{context.accountId}</strong> and a role
                  that can create CloudFormation stacks and IAM roles.
                </>
              ) : (
                <>
                  Sign in to AWS account <strong>{context.accountId}</strong>.
                  Check the account menu at the top right before approving.
                </>
              )}
              <div className="install-guide-open">
                {!launched ? (
                  // aria-disabled keeps keyboard focus here while preparing.
                  <button
                    className="button"
                    aria-disabled={pending || undefined}
                    aria-busy={pending}
                    onClick={pending ? undefined : onOpenAWS}
                  >
                    {pending ? "Preparing installation…" : "Open AWS ↗"}
                  </button>
                ) : handoffURL ? (
                  <button
                    className="button secondary"
                    onClick={() => {
                      window.open(handoffURL, "_blank", "noopener,noreferrer");
                      onReopen?.();
                    }}
                  >
                    Open AWS again ↗
                  </button>
                ) : null}
              </div>
              {!launched && error}
              {launched && popupBlocked && (
                <p className="install-request-error" role="alert">
                  Your browser didn’t open the AWS tab. Use Open AWS again; it
                  keeps the same installation.
                </p>
              )}
              {launched && approvalExpired && installation && (
                <p className="install-request-error" role="alert">
                  The AWS approval this tab opened has expired. If you haven’t
                  created the stack yet,{" "}
                  <a href={`/install?installation=${installation.id}`}>
                    start again from your saved installation
                  </a>
                  .
                </p>
              )}
            </li>
            <li>
              On <strong>Quick create stack</strong>, keep the prefilled
              details, check the IAM acknowledgement and choose{" "}
              <strong>Create stack</strong>.
            </li>
            <li>Follow live progress here. You don’t need to wait in AWS.</li>
          </ol>
          <p className="quiet-note">
            Nothing is created until you choose Create stack, and MAR never
            receives AWS credentials.{" "}
            <a href="/install/help" target="_blank" rel="noopener">
              Step-by-step AWS help ↗
            </a>
          </p>
        </div>
        {launched ? (
          <SetupHandoff
            installation={installation!}
            region={context.region}
            footer={footer}
          />
        ) : (
          <>
            <div className="install-guide-status">
              <AwsTimeline stage={null} />
              <section
                className="notice installation-live-progress"
                aria-label="Installation status"
              >
                <h2>Not started</h2>
                <dl className="installation-guidance">
                  <div>
                    <dt>Your action</dt>
                    <dd className="installation-action">
                      <ActionIcon />
                      Open AWS, sign in and choose Create stack.
                    </dd>
                  </div>
                  <div>
                    <dt>What happens next</dt>
                    <dd>
                      Live progress appears here once AWS starts reporting.
                    </dd>
                  </div>
                </dl>
              </section>
              <p className="quiet-note" id="install-continue-note">
                Continue opens your private AWS setup page, where you connect
                GitHub. It becomes available when that page is ready.
              </p>
            </div>
            {footer(false)}
          </>
        )}
      </div>
    </section>
  );
}

const handoffStages = [
  "github_setup",
  "github_connecting",
  "confirm_installation",
];
// Seconds a keyboard or screen-reader user has to choose Stay on this page
// before automatic opening (WCAG 2.2.1 allows at least 20).
const COUNTDOWN = 20;
type Ticket = SetupTicket & {
  stage: string;
  received: number;
  clock: ServerClock;
};
// A ticket is usable only while its report is fresh, its stage still leads to
// the private setup page and its sealed deadline has not passed, all by MAR's
// clock from the report's response.
const usable = (ticket: Ticket | null): ticket is Ticket => {
  if (!ticket) return false;
  const now = serverNow(ticket.clock);
  return (
    handoffStages.includes(ticket.stage) &&
    now - ticket.received <= 180000 &&
    ticket.expires > now
  );
};

// Opens the private AWS setup page only from the latest fresh report whose
// envelope verifies with this tab's setup token. Every navigation rechecks it.
function SetupHandoff({
  installation,
  region,
  footer,
}: {
  installation: ContinuingInstallation;
  region: string;
  // The guide footer; Continue is enabled only by this verified ticket.
  footer: (ready: boolean, proceed: () => void) => React.ReactNode;
}) {
  const [ticket, setTicket] = useState<Ticket | null>(null),
    [invalid, setInvalid] = useState(false),
    [expired, setExpired] = useState(false),
    [stage, setStage] = useState(""),
    [seconds, setSeconds] = useState<number | null>(null),
    [visible, setVisible] = useState(true),
    [checked, setChecked] = useState(0),
    [waitingSince, setWaitingSince] = useState<number | null>(null);
  const latest = useRef<Ticket | null>(null),
    generation = useRef(0);
  const launch =
    typeof window === "undefined" ? null : readLaunch(installation.id);
  const onKnown = useCallback(() => {}, []);
  const onUpdate = useCallback(
    (progress: Progress | null, clock: ServerClock | null) => {
      const run = ++generation.current;
      // A newer report invalidates the prior authority while its envelope is
      // being verified, including if a countdown ticks during decryption.
      latest.current = null;
      const received = progress ? Date.parse(progress.received_at) : 0;
      const fresh = progress && clock && serverNow(clock) - received <= 180000;
      setChecked(Date.now());
      // AWS completion is durable (the reporter stops after it), so it keeps
      // its action route when old. It never creates handoff authority: the
      // ticket below still requires a fresh report.
      setStage(
        fresh || progress?.stage === "aws_complete" ? progress!.stage : "",
      );
      const current = readLaunch(installation.id);
      const done = (next: Ticket | null, failed: boolean, lapsed: boolean) => {
        if (run !== generation.current) return;
        latest.current = next;
        setTicket(next);
        setInvalid(failed);
        setExpired(lapsed);
      };
      if (!fresh || !progress.handoff || !current)
        return done(null, false, false);
      void openSetupHandoff(
        progress.handoff,
        installation.id,
        current,
        serverNow(clock),
      ).then((opened) =>
        opened && "url" in opened
          ? done(
              { ...opened, stage: progress.stage, received, clock },
              false,
              false,
            )
          : done(null, !opened, Boolean(opened)),
      );
    },
    [installation.id],
  );
  useEffect(
    () => () => {
      // Ignore decryptions that finish after this view is gone.
      generation.current++;
    },
    [],
  );
  useEffect(() => {
    const update = () => setVisible(document.visibilityState === "visible");
    update();
    document.addEventListener("visibilitychange", update);
    return () => document.removeEventListener("visibilitychange", update);
  }, []);
  const ready = usable(ticket);
  // A verified link whose sealed deadline passes is never opened.
  const lapsed =
    expired || Boolean(ticket && ticket.expires <= serverNow(ticket.clock));
  // Bounded wait for a link that older releases never send. Polling continues,
  // and each refresh rechecks whether 90 seconds have passed.
  const waiting =
    handoffStages.includes(stage) &&
    launch !== null &&
    !ready &&
    !invalid &&
    !lapsed;
  if (waiting && waitingSince === null && checked) setWaitingSince(checked);
  // A failed or stale refresh keeps the wait; a fresh other stage ends it.
  if (
    waitingSince !== null &&
    (ready || invalid || (stage && !handoffStages.includes(stage)))
  )
    setWaitingSince(null);
  const late = waitingSince !== null && checked - waitingSince >= 90000;
  const automatic =
    ready &&
    ticket!.stage === "github_setup" &&
    visible &&
    launch !== null &&
    !launch.opened;
  useEffect(() => {
    if (!automatic) {
      setSeconds(null);
      return;
    }
    setSeconds(COUNTDOWN);
    // Clamped at zero: batched or throttled ticks must still reach it.
    const timer = setInterval(
      () =>
        setSeconds((value) => (value === null ? null : Math.max(0, value - 1))),
      1000,
    );
    return () => clearInterval(timer);
  }, [automatic]);
  const open = useCallback(
    (manual: boolean) => {
      const current = readLaunch(installation.id),
        next = latest.current;
      if (!current || !usable(next)) {
        setSeconds(null);
        setExpired(Boolean(next) && next!.expires <= serverNow(next!.clock));
        setTicket(null);
        latest.current = null;
        return;
      }
      // Automatic opening needs a visible tab, the GitHub-setup stage and an
      // unused launch, so a hidden tab or Back never navigates by surprise.
      if (
        !manual &&
        (document.visibilityState !== "visible" ||
          next.stage !== "github_setup" ||
          current.opened)
      )
        return setSeconds(null);
      saveLaunch(installation.id, { ...current, opened: true });
      location.assign(next.url);
    },
    [installation.id],
  );
  useEffect(() => {
    if (seconds === 0) open(false);
  }, [seconds, open]);
  return (
    <>
      <div className="install-guide-status">
        <InstallationProgress
          timeline
          installation={installation}
          onKnown={onKnown}
          onUpdate={onUpdate}
        />
        {(stage === "needs_attention" || stage === "aws_complete") &&
          launch && (
            // These actions happen through the existing setup stack, not the
            // sealed handoff, which only covers the GitHub setup stages.
            <div className="install-wizard-actions">
              <a
                className="button secondary"
                href={awsSetupConsoleURL(
                  region,
                  installation.installer_interface,
                )}
                target="_blank"
                rel="noopener noreferrer"
              >
                Open the setup stack in AWS ↗
              </a>
              <span className="quiet-note">
                Then choose <strong>Outputs</strong> →{" "}
                <strong>ContinueSetup</strong>.
              </span>
            </div>
          )}
        {ready && (
          <div className="notice install-wizard-handoff" role="status">
            {/* Announced once; the visible countdown is not re-announced. */}
            {seconds !== null && seconds > 0 ? (
              <>
                <p>
                  Your private AWS setup page is ready. It opens automatically
                  in {COUNTDOWN} seconds unless you choose Stay on this page.
                </p>
                <p className="quiet-note" aria-hidden="true">
                  Opening in {seconds} second{seconds === 1 ? "" : "s"}.
                </p>
              </>
            ) : (
              <p>
                Your private AWS setup page is ready. Continue to connect
                GitHub.
              </p>
            )}
            <div className="install-wizard-actions">
              {seconds !== null && seconds > 0 && (
                <button
                  className="button secondary"
                  onClick={() => {
                    const current = readLaunch(installation.id);
                    if (current)
                      saveLaunch(installation.id, { ...current, opened: true });
                    setSeconds(null);
                  }}
                >
                  Stay on this page
                </button>
              )}
            </div>
          </div>
        )}
        {waiting && !late && (
          <p className="quiet-note" role="status">
            Waiting for AWS to send your private setup link. This page checks
            automatically.
          </p>
        )}
        {!stage && launch && !ready && !invalid && !lapsed && (
          // No fresh AWS report yet (or stale/unavailable): ContinueSetup may
          // not exist yet, so point to the AWS console and installation help.
          <p className="quiet-note">
            Not seeing progress after a few minutes?{" "}
            <a
              href={awsSetupConsoleURL(
                region,
                installation.installer_interface,
              )}
              target="_blank"
              rel="noopener noreferrer"
            >
              Check the setup stack in AWS ↗
            </a>{" "}
            or{" "}
            <a href="/install/help" target="_blank" rel="noopener">
              read installation help ↗
            </a>
            .
          </p>
        )}
        {(invalid || lapsed || late || !launch) && (
          <div className="notice" role={invalid || lapsed ? "alert" : "status"}>
            <p>
              {lapsed
                ? "Your private setup link expired before it opened, so this page won’t open it."
                : invalid
                  ? "MAR couldn’t verify the AWS setup link for this browser, so it won’t open it."
                  : late
                    ? "Your private setup link hasn’t arrived yet. This page keeps checking."
                    : "This tab didn’t start the installation, so it can’t open your private setup page automatically."}{" "}
              You can open the setup stack in AWS, choose{" "}
              <strong>Outputs</strong> and use the{" "}
              <strong>ContinueSetup</strong> link.
            </p>
            <div className="install-wizard-actions">
              <a
                className="button secondary"
                href={awsSetupConsoleURL(
                  region,
                  installation.installer_interface,
                )}
                target="_blank"
                rel="noopener noreferrer"
              >
                Open the setup stack in AWS ↗
              </a>
            </div>
          </div>
        )}
        {!ready && (
          <p className="quiet-note" id="install-continue-note">
            {stage === "needs_attention" || stage === "aws_complete"
              ? "Continue only opens your private setup page during GitHub setup. For this step, use the setup stack in AWS."
              : "Continue opens your private AWS setup page, where you connect GitHub. It becomes available when that page is ready."}
          </p>
        )}
      </div>
      {footer(ready, () => open(true))}
    </>
  );
}
