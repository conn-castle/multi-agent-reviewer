"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import {
  currentStateCheck,
  installationAttention,
  installationSteps,
  RefreshStatus,
  StepEstimate,
  serverNow,
  useInstallationProgress,
  type ServerClock,
} from "./InstallationProgress";
import type { Installation as ContinuingInstallation } from "./Installations";
import type {
  InstallationProgress as Progress,
  InstallationStage,
} from "../lib/installation-status";
import { confirmedInstallationSteps } from "../lib/installation-progress";
import { isDashboardURL } from "../lib/installation-details";
import {
  awsSetupConsoleURL,
  awsStackConsoleURL,
} from "../lib/installation-selection";
import {
  openSetupHandoff,
  readLaunch,
  type SetupTicket,
} from "../lib/setup-handoff";

// Step 2 is the AWS guide before AWS opens. A launched installation keeps the
// same view (3 is the restored launch value), driven by live status.
export type WizardStep = 2 | 3;
type WizardContext = {
  accountId: string;
  region: string;
  admin: string;
  mode: "console" | "sso" | null;
  portalHost?: string;
  portalURL?: string;
};

// The overall installation steps, shared with the private AWS setup pages.
const journeySteps = installationSteps;

// What the current step shows. Steps before `done` are confirmed complete;
// `current` is the displayed step, including its completion before Continue
// (null when no step can be confirmed).
type View = {
  current: number | null;
  done: number;
  // Labels the current step when its report is old or unavailable.
  historical?: boolean;
  title: string;
  description: React.ReactNode;
  // Omitted when the latest status cannot support a current instruction.
  action?: React.ReactNode;
  next?: React.ReactNode;
  busy?: boolean;
  confirmed?: boolean;
  // The current step stopped and needs attention.
  blocked?: boolean;
  // Recovery is in an existing application's stack, not this setup's.
  existingApplication?: boolean;
};

function Journey({
  view,
  children,
}: {
  view: View;
  children: React.ReactNode;
}) {
  const finished = view.done === journeySteps.length;
  return (
    <>
      <ol className="journey-milestones" aria-label="Installation progress">
        {journeySteps.map((label, index) => {
          const done = index < view.done;
          const active = index === view.current;
          const blocked = active && !done && view.blocked;
          return (
            <li
              key={label}
              className={[
                done && "done",
                active && "active",
                blocked && "blocked",
              ]
                .filter(Boolean)
                .join(" ")}
              aria-current={active && !view.historical ? "step" : undefined}
            >
              <span className="journey-step-number" aria-hidden="true">
                {done ? "✓" : blocked ? "!" : index + 1}
              </span>
              <span>
                {label}
                <small>
                  {done
                    ? "Complete"
                    : blocked
                      ? "Needs attention"
                      : view.blocked && !active
                        ? "Not complete"
                        : view.historical
                          ? active
                            ? "Last reported"
                            : "Not confirmed"
                          : active
                            ? "In progress"
                            : view.current === null && !finished
                              ? "Not confirmed"
                              : "Up next"}
                </small>
              </span>
            </li>
          );
        })}
      </ol>
      <section className="journey-current" aria-label="Installation status">
        <p className="journey-step-label">
          {finished
            ? "Installation finished"
            : view.current === null
              ? "Installation status"
              : `Step ${view.current + 1} of 3 · ${journeySteps[view.current]}`}
        </p>
        <div aria-live="polite" aria-atomic="true">
          <h2>
            {view.busy && (
              <span className="journey-spinner" aria-hidden="true" />
            )}
            {view.confirmed && (
              <span className="journey-check" aria-hidden="true">
                ✓
              </span>
            )}
            {view.title}
          </h2>
          <p className="journey-description">{view.description}</p>
        </div>
        {view.action && (
          <dl className="journey-guidance">
            <div className="journey-guidance-action">
              <dt>Your action</dt>
              <dd>
                <span>{view.action}</span>
              </dd>
            </div>
            <div className="journey-guidance-next">
              <dt>What happens next</dt>
              <dd>
                <span>{view.next}</span>
              </dd>
            </div>
          </dl>
        )}
        {children}
      </section>
    </>
  );
}

// Mode-specific AWS approval instructions.
function GuideSteps({ context }: { context: WizardContext }) {
  return (
    <ol className="install-guide-steps">
      <li>
        {context.mode === "sso" ? (
          <>
            {context.portalURL ? (
              <a
                href={context.portalURL}
                target="_blank"
                rel="noopener noreferrer"
              >
                Sign in through your AWS access portal
                {context.portalHost ? ` (${context.portalHost})` : ""}{" "}
                <span aria-hidden="true">↗</span>
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            ) : (
              <>
                Sign in through your AWS access portal
                {context.portalHost ? ` (${context.portalHost})` : ""}
              </>
            )}
            , choose account <strong>{context.accountId}</strong> and a role
            that can create CloudFormation stacks and IAM roles. Already signed
            in? Skip to <strong>Open AWS</strong>.
          </>
        ) : (
          <>
            Sign in to AWS account <strong>{context.accountId}</strong>. Check
            the account menu at the top right before approving.
          </>
        )}
      </li>
      <li>
        On <strong>Quick create stack</strong>, verify account{" "}
        <strong>{context.accountId}</strong> and your deployment role in the
        top-right AWS account menu (if another session is active, switch to that
        account and reopen <strong>Open AWS</strong> from here), keep the
        prefilled details, acknowledge the IAM permissions and choose{" "}
        <strong>Create stack</strong>.
      </li>
      <li>
        When the setup stack shows <strong>CREATE_COMPLETE</strong>, come back
        to this MAR tab. Progress appears here automatically.
      </li>
    </ol>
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
  // Focus once when the wizard opens; later status changes keep the reader's
  // place instead of jumping back to the heading.
  useEffect(() => {
    heading.current?.focus();
  }, []);
  const launched = step !== 2 && Boolean(installation);
  return (
    <section
      className="setup installation-setup install-wizard journey"
      aria-labelledby="wizard-title"
    >
      <a className="back" href="/account#installations">
        ← Your installations
      </a>
      <p className="journey-overline">Your AWS installation</p>
      <h1 id="wizard-title" tabIndex={-1} ref={heading}>
        Let’s get MAR up and running.
      </h1>
      <p className="journey-intro">
        Follow your installation here. We’ll let you know when there’s something
        to do.
      </p>
      <dl className="journey-context" aria-label="Installation details">
        <div>
          <dt>AWS account</dt>
          <dd>{context.accountId}</dd>
        </div>
        <div>
          <dt>Region</dt>
          <dd>{context.region}</dd>
        </div>
        <div>
          <dt>GitHub administrator</dt>
          <dd>@{context.admin}</dd>
        </div>
        {context.mode && (
          <div>
            <dt>AWS sign-in</dt>
            <dd>
              {context.mode === "sso"
                ? "IAM Identity Center (SSO)"
                : "AWS console"}
            </dd>
          </div>
        )}
      </dl>
      <div className="install-wizard-panel journey-panel">
        {launched ? (
          <LaunchedJourney
            installation={installation!}
            context={context}
            handoffURL={handoffURL}
            popupBlocked={popupBlocked}
            approvalExpired={approvalExpired}
            onReopen={onReopen}
          />
        ) : (
          <Journey
            view={{
              current: 0,
              done: 0,
              title: "Approve MAR in your AWS account.",
              description:
                "First, AWS creates your MAR dashboard. After you connect GitHub, you’ll sign in to that dashboard to finish setup.",
              action: "Open AWS and approve stack creation.",
              next: "AWS prepares your MAR dashboard using the permissions you approve.",
            }}
          >
            {context.mode && <GuideSteps context={context} />}
            <div className="journey-actions">
              {/* aria-disabled keeps keyboard focus here while preparing. */}
              <button
                className="button"
                aria-disabled={pending || undefined}
                aria-busy={pending}
                onClick={pending ? undefined : onOpenAWS}
              >
                {pending ? (
                  "Preparing installation…"
                ) : (
                  <>
                    <span>
                      Open AWS <span aria-hidden="true">↗</span>
                    </span>
                    <span className="sr-only"> (opens in a new tab)</span>
                  </>
                )}
              </button>
              {!pending && (
                <button
                  className="journey-text-button"
                  type="button"
                  onClick={onEdit}
                >
                  Edit details
                </button>
              )}
            </div>
            {error}
            <p className="quiet-note">
              Nothing is created until you choose Create stack. MAR never
              receives your AWS credentials.
            </p>
          </Journey>
        )}
        <details className="journey-help">
          <summary>Need help or stepping away?</summary>
          <p>
            Closing this tab doesn’t cancel AWS work. Reopen this installation
            from your <a href="/account#installations">MAR account</a> to
            continue; your saved details are kept.{" "}
            <a
              href="/docs/install#approve-aws-setup"
              target="_blank"
              rel="noopener"
            >
              Step-by-step AWS help <span aria-hidden="true">↗</span>
              <span className="sr-only"> (opens in a new tab)</span>
            </a>
          </p>
        </details>
      </div>
    </section>
  );
}

const handoffStages = [
  "github_setup",
  "github_connecting",
  "confirm_installation",
];
// Completed milestones wait for Continue without automatic checks. GitHub
// connecting is in progress, so its updates keep arriving.
const completedHandoffStages = ["github_setup", "confirm_installation"];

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

// GitHub completion continues straight to dashboard sign-in/Finish setup,
// rather than repeating the completed-step confirmation on another page.
const ticketDestination = (ticket: Ticket) =>
  ticket.stage === "confirm_installation"
    ? new URL(ticket.url).origin + "/"
    : ticket.url;

// The current step for a fresh report, by reported stage. Needs attention is
// derived from its reason and retained checkpoint (attentionView).
const reported: Record<Exclude<InstallationStage, "needs_attention">, View> = {
  setup_started: {
    current: 0,
    done: 0,
    busy: true,
    title: "Preparing your MAR dashboard.",
    description:
      "AWS has started your installation. Next, it verifies the administrator and creates the dashboard where you’ll manage MAR.",
    action: "Nothing to do right now — AWS is working automatically.",
    next: "Connect GitHub, then finish setup in your MAR dashboard.",
  },
  installing: {
    current: 0,
    done: 0,
    busy: true,
    title: "Preparing your MAR dashboard.",
    description:
      "AWS is verifying the administrator and creating the dashboard where you’ll manage MAR.",
    action: "Nothing to do right now — AWS is working automatically.",
    next: "Connect GitHub, then finish setup in your MAR dashboard.",
  },
  // Completion belongs to the step that just finished, until Continue.
  github_setup: {
    current: 0,
    done: 1,
    confirmed: true,
    title: "Your MAR dashboard is ready.",
    description:
      "AWS has created your MAR dashboard. Connect GitHub next so MAR can finish configuring the installation.",
    action: "Choose Continue to GitHub setup.",
    next: "Choose a GitHub account, approve App creation on GitHub, and select the repositories MAR can review.",
  },
  github_connecting: {
    current: 1,
    done: 1,
    busy: false,
    title: "GitHub setup.",
    description:
      "Your private setup page shows when AWS is working and when you need to act.",
    action: "Choose Continue to GitHub setup.",
    next: "Follow the instructions on that page when it asks for GitHub approval.",
  },
  confirm_installation: {
    current: 1,
    done: 2,
    confirmed: true,
    title: "GitHub is connected.",
    description:
      "MAR has verified repository access and saved your GitHub connection in AWS.",
    action:
      "Choose Continue, sign in to your MAR dashboard with your approved GitHub account and finish setup there.",
    next: "AWS creates the remaining resources MAR needs to run reviews.",
  },
  completing: {
    current: 2,
    done: 2,
    busy: true,
    title: "Finishing setup in AWS.",
    description:
      "Your dashboard and GitHub connection are ready. AWS is now creating the remaining resources MAR needs to run reviews.",
    action: "Nothing to do right now — AWS is working automatically.",
    next: "This page shows when AWS confirms setup is complete.",
  },
  aws_complete: {
    current: null,
    done: 3,
    confirmed: true,
    title: "Your AWS resources are ready.",
    description:
      "AWS resources are ready, GitHub is connected, and this installation is linked to your MAR account. Continue to your workspace to connect the providers for your reviews.",
    action: (
      <>
        Open the setup stack in AWS, then choose <strong>Outputs</strong> →{" "}
        <strong>ContinueSetup</strong> to open your MAR dashboard.
      </>
    ),
    next: "Connect the required review providers in your workspace, then start your first review.",
  },
};

// Keeps the confirmed steps and names the blocked one, as the account details
// do. The next step names the real destination, the setup stack's
// ContinueSetup output; this page holds no recovery authority itself.
function reportedView(progress: Progress): View {
  if (progress.stage === "needs_attention") {
    const attention = installationAttention(progress);
    // An existing application is never adopted; this setup isn't resumed.
    const existingApplication = progress.reason === "application_exists";
    return {
      current: attention.blocked,
      done: attention.done,
      blocked: true,
      existingApplication,
      title: attention.title,
      description: attention.summary,
      action: attention.next,
      next: existingApplication
        ? "This setup stays paused and doesn’t change the existing installation."
        : (attention.done ? "Completed steps are kept. " : "") +
          "Installation stays paused until the issue is resolved.",
    };
  }
  const view = reported[progress.stage];
  // A retry keeps the steps AWS already confirmed.
  return {
    ...view,
    ...(progress.stage === "installing" && progress.message
      ? { title: "Preparing review tools", description: progress.message }
      : {}),
    done: Math.max(view.done, confirmedInstallationSteps(progress)),
  };
}

// Follows the launched installation from live status. The private AWS setup
// page opens only from the latest fresh report whose envelope verifies with
// this tab's setup token; every navigation rechecks it.
function LaunchedJourney({
  installation,
  context,
  handoffURL,
  popupBlocked,
  approvalExpired,
  onReopen,
}: {
  installation: ContinuingInstallation;
  context: WizardContext;
  handoffURL?: string;
  popupBlocked: boolean;
  approvalExpired: boolean;
  onReopen?: () => void;
}) {
  const [ticket, setTicket] = useState<Ticket | null>(null),
    [invalid, setInvalid] = useState(false),
    [expired, setExpired] = useState(false),
    [opening, setOpening] = useState(false),
    [stage, setStage] = useState(""),
    [checkedAt, setCheckedAt] = useState(0),
    [dashboardLookupRetry, setDashboardLookupRetry] = useState(0),
    [waitingSince, setWaitingSince] = useState<number | null>(null),
    // The token-free dashboard origin of a handoff this tab verified. It is
    // only a destination, kept after the handoff itself expires, and never
    // setup authority.
    [dashboard, setDashboard] = useState<{
      installation: string;
      origin: string;
    } | null>(null),
    // Validated dashboard URL reported to MAR's website once the installation
    // finishes linking, scoped per installation so it never leaks across IDs.
    [reportedDashboard, setReportedDashboard] = useState<{
      installation: string;
      url: string;
    } | null>(() =>
      isDashboardURL(installation.details?.dashboard_url)
        ? {
            installation: installation.id,
            url: installation.details!.dashboard_url,
          }
        : null,
    );
  const latest = useRef<Ticket | null>(null),
    generation = useRef(0),
    // The status generation when Continue asked to revalidate, if pending.
    continueRequested = useRef<number | null>(null),
    openingTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined),
    dashboardLookup = useRef<{
      installation: string;
      controller: AbortController;
    } | null>(null),
    pendingDashboardLookup = useRef(false);
  const launch =
    typeof window === "undefined" ? null : readLaunch(installation.id);
  // A stopped or uncommitted navigation never returns here; Continue becomes
  // available again rather than staying busy.
  const assign = useCallback((url: string) => {
    location.assign(url);
    clearTimeout(openingTimer.current);
    openingTimer.current = setTimeout(() => setOpening(false), 15000);
  }, []);
  const onUpdate = useCallback(
    (progress: Progress | null, clock: ServerClock | null) => {
      const run = ++generation.current;
      // A newer report invalidates the prior authority while its envelope is
      // being verified, including if a countdown ticks during decryption.
      latest.current = null;
      const received = progress ? Date.parse(progress.received_at) : 0;
      const fresh = progress && clock && serverNow(clock) - received <= 180000;
      setCheckedAt(Date.now());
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
        if (next)
          setDashboard({
            installation: installation.id,
            origin: new URL(next.url).origin,
          });
        setTicket(next);
        setInvalid(failed);
        setExpired(lapsed);
        // An aged link is revalidated only after an explicit Continue click.
        // Any verified, usable link answers it, including a decryption that
        // was already in flight. Only the check the click requested can
        // consume it without one, so an older result can't cancel the click
        // and later automatic retries can't unexpectedly navigate.
        const requested = continueRequested.current;
        if (requested !== null && usable(next)) {
          continueRequested.current = null;
          assign(ticketDestination(next));
        } else if (requested !== null && run > requested) {
          continueRequested.current = null;
          setOpening(false);
        }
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
    [installation.id, assign],
  );
  const paused = ticket !== null && completedHandoffStages.includes(stage);
  // The guided installation follows AWS's ten-second reports closely.
  const status = useInstallationProgress(
    installation,
    onUpdate,
    undefined,
    5000,
    paused,
  );
  useEffect(() => {
    const returned = () => setOpening(false);
    window.addEventListener("pageshow", returned);
    return () => {
      // Ignore decryptions that finish after this view is gone.
      generation.current++;
      clearTimeout(openingTimer.current);
      window.removeEventListener("pageshow", returned);
    };
  }, []);
  const ready = usable(ticket);
  // A verified link whose sealed deadline passes is never opened.
  const lapsed =
    expired || Boolean(ticket && ticket.expires <= serverNow(ticket.clock));
  // A delayed handoff remains recoverable. Polling continues,
  // and each refresh rechecks whether 90 seconds have passed.
  const waiting =
    handoffStages.includes(stage) &&
    launch !== null &&
    !ready &&
    !invalid &&
    !lapsed;
  // A failed or stale refresh keeps the wait; a fresh other stage ends it.
  const stopWaiting =
    ready || invalid || Boolean(stage && !handoffStages.includes(stage));
  useEffect(() => {
    if (waiting && waitingSince === null && checkedAt) {
      setWaitingSince(checkedAt);
    } else if (waitingSince !== null && stopWaiting) {
      setWaitingSince(null);
    }
  }, [waiting, waitingSince, checkedAt, stopWaiting]);
  const late = waitingSince !== null && checkedAt - waitingSince >= 90000;
  const open = useCallback(() => {
    if (opening) return;
    const current = readLaunch(installation.id),
      next = latest.current;
    if (!current || !usable(next)) {
      setTicket(null);
      latest.current = null;
      if (current) {
        setOpening(true);
        continueRequested.current = generation.current;
        status.refresh();
      }
      return;
    }
    setOpening(true);
    assign(ticketDestination(next));
  }, [installation.id, status.refresh, opening, assign]);

  const { progress, error, checked, clock } = status;
  const last = progress ? reportedView(progress) : null;
  const setupStack = awsSetupConsoleURL(context.region);
  const stackLink = (
    <a
      className="button secondary"
      href={setupStack}
      target="_blank"
      rel="noopener noreferrer"
    >
      <span>
        Open the setup stack in AWS <span aria-hidden="true">↗</span>
      </span>
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
  // Old or unavailable status keeps only what was last confirmed.
  const historical = (title: string, description: string): View => ({
    current: last?.current ?? null,
    done: last?.done ?? 0,
    historical: true,
    title,
    description,
  });
  // A last report that needed attention is checked again in AWS, not retried.
  const lastAttention = progress?.stage === "needs_attention";
  let view: View;
  if (error)
    view = historical(
      "Automatic status is unavailable",
      lastAttention
        ? `We could not refresh installation status, and the last report needed attention. ${currentStateCheck}`
        : "We could not refresh installation status. Updates will retry automatically; your AWS installation continues independently. Open ContinueSetup for current progress.",
    );
  else if (status.stale)
    view = historical(
      "Waiting for a fresh AWS update",
      lastAttention
        ? `The last report, more than three minutes old, needed attention. ${currentStateCheck}`
        : "The last report is more than three minutes old. Open the setup stack in AWS to check its current state. A delayed update does not mean installation failed.",
    );
  else if (!checked)
    view = {
      current: 0,
      done: 0,
      busy: true,
      title: "Checking installation status…",
      description: "Getting the latest report from AWS.",
    };
  else if (!progress)
    view = {
      current: 0,
      done: 0,
      busy: false,
      title: handoffURL
        ? "Waiting for AWS approval…"
        : "Continue your saved AWS setup.",
      description: handoffURL
        ? "Finish approving Create stack in your AWS tab, then return here. No AWS report has arrived yet, so this page can’t confirm that setup has started."
        : "Your setup is saved, but AWS hasn’t reported progress yet. If you already chose Create stack, check that setup in AWS. If you haven’t, review your saved details to reopen approval.",
      action: handoffURL
        ? "Finish signing in to AWS and choose Create stack."
        : "Check your existing setup stack, or review AWS details if setup hasn’t started.",
      next: "Once you start installation, it may take a few minutes for progress to appear here.",
    };
  else view = last!;
  useEffect(() => {
    const initialUrl = installation.details?.dashboard_url;
    setReportedDashboard(
      isDashboardURL(initialUrl)
        ? { installation: installation.id, url: initialUrl }
        : null,
    );
  }, [installation.id, installation.details?.dashboard_url]);
  const dashboardOrigin =
    dashboard?.installation === installation.id ? dashboard.origin : null;
  const reportedDashboardURL =
    reportedDashboard?.installation === installation.id
      ? reportedDashboard.url
      : null;
  useEffect(() => {
    return () => {
      pendingDashboardLookup.current = false;
      dashboardLookup.current?.controller.abort();
      dashboardLookup.current = null;
    };
  }, [installation.id]);
  useEffect(() => {
    if (stage !== "aws_complete" || dashboardOrigin || reportedDashboardURL) {
      pendingDashboardLookup.current = false;
      dashboardLookup.current?.controller.abort();
      dashboardLookup.current = null;
      return;
    }
    if (dashboardLookup.current?.installation === installation.id) {
      pendingDashboardLookup.current = true;
      return;
    }
    dashboardLookup.current?.controller.abort();
    pendingDashboardLookup.current = false;
    const controller = new AbortController();
    const targetId = installation.id;
    let found = false;
    dashboardLookup.current = { installation: targetId, controller };
    fetch("/api/account/installations", {
      credentials: "same-origin",
      cache: "no-store",
      signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10_000)]),
    })
      .then((res) => (res.ok ? res.json() : null))
      .then((data) => {
        if (controller.signal.aborted || !Array.isArray(data?.installations))
          return;
        const match = data.installations.find(
          (item: { id?: unknown }) => item?.id === targetId,
        );
        const url = match?.details?.dashboard_url;
        if (isDashboardURL(url)) {
          found = true;
          setReportedDashboard({ installation: targetId, url });
        }
      })
      .catch(() => {})
      .finally(() => {
        if (dashboardLookup.current?.controller !== controller) return;
        dashboardLookup.current = null;
        if (
          !controller.signal.aborted &&
          !found &&
          pendingDashboardLookup.current
        ) {
          pendingDashboardLookup.current = false;
          setDashboardLookupRetry((n) => n + 1);
        }
      });
  }, [
    stage,
    dashboardOrigin,
    reportedDashboardURL,
    installation.id,
    checkedAt,
    dashboardLookupRetry,
  ]);
  const resolvedDashboardURL = dashboardOrigin
    ? `${dashboardOrigin}/`
    : reportedDashboardURL;
  const completeWithDashboard =
    progress?.stage === "aws_complete" && resolvedDashboardURL !== null;
  if (completeWithDashboard)
    view = {
      ...view,
      action: "Open your MAR dashboard to connect your review providers.",
    };
  const handoff = !error && !status.stale && handoffStages.includes(stage);
  if (handoff && !ready) {
    view = {
      ...view,
      action:
        invalid || lapsed || late || !launch
          ? "Open the setup stack in AWS and choose ContinueSetup from Outputs."
          : "Stay on this page while it looks for your private setup link.",
      next:
        stage === "confirm_installation"
          ? "Sign in with your approved GitHub account and choose Finish setup in your MAR dashboard."
          : view.next,
    };
  }
  return (
    <Journey view={view}>
      {checked && !error && !progress && handoffURL && (
        <StepEstimate
          stage="waiting"
          started={null}
          clock={clock}
          label="Waiting for AWS to report setup"
        />
      )}
      {
        // Until AWS reports, the same approval stays available, even while
        // status can't be checked.
        !progress && (
          <>
            {handoffURL && <GuideSteps context={context} />}
            {handoffURL && (
              <div className="journey-actions">
                <button
                  className="button"
                  onClick={() => {
                    window.open(handoffURL, "_blank", "noopener,noreferrer");
                    onReopen?.();
                  }}
                >
                  <span>
                    Open AWS <span aria-hidden="true">↗</span>
                  </span>
                  <span className="sr-only"> (opens in a new tab)</span>
                </button>
              </div>
            )}
            {!handoffURL && (
              <div className="journey-actions">
                {stackLink}
                <a
                  className="button secondary"
                  href={`/install?installation=${installation.id}`}
                >
                  Review AWS setup details
                </a>
              </div>
            )}
            {popupBlocked && (
              <p className="install-request-error" role="alert">
                Your browser didn’t open the AWS tab. Use Open AWS; it keeps the
                same installation.
              </p>
            )}
            {approvalExpired && (
              <p className="install-request-error" role="alert">
                The AWS approval this tab opened has expired. If you haven’t
                created the stack yet,{" "}
                <a href={`/install?installation=${installation.id}`}>
                  start again from your saved installation
                </a>
                .
              </p>
            )}
            {checked && (
              <p className="quiet-note">
                Not seeing progress after a few minutes?{" "}
                <a href={setupStack} target="_blank" rel="noopener noreferrer">
                  Check the setup stack in AWS <span aria-hidden="true">↗</span>
                  <span className="sr-only"> (opens in a new tab)</span>
                </a>{" "}
                or{" "}
                <a href="/docs/troubleshooting" target="_blank" rel="noopener">
                  read installation help <span aria-hidden="true">↗</span>
                  <span className="sr-only"> (opens in a new tab)</span>
                </a>
                .
              </p>
            )}
          </>
        )
      }
      {!error &&
        !status.stale &&
        (progress?.stage === "setup_started" ||
          progress?.stage === "installing" ||
          progress?.stage === "completing") && (
          <StepEstimate
            stage={progress.stage}
            // This page doesn't know when the Finish setup execution
            // started, so it shows only the usual range.
            started={
              progress.stage === "completing" ? null : status.phaseStartedAt
            }
            clock={clock}
            label={
              progress.stage === "completing"
                ? "Creating resources for reviews"
                : "Creating your MAR dashboard in AWS"
            }
          />
        )}
      {completeWithDashboard ? (
        <div className="journey-actions">
          <a
            className="button"
            href={resolvedDashboardURL}
            target="_blank"
            rel="noopener noreferrer"
          >
            Open your MAR dashboard <span aria-hidden="true">↗</span>
            <span className="sr-only"> (opens in a new tab)</span>
          </a>
        </div>
      ) : (
        (stage === "needs_attention" ||
          stage === "aws_complete" ||
          ((error || status.stale) && lastAttention)) && (
          // Without a dashboard this tab verified, these actions use a stack
          // in AWS, never the sealed GitHub-setup handoff: an existing
          // application's own stack for a fresh report naming one, otherwise
          // the setup stack, where ContinueSetup shows the current state.
          <div className="journey-actions">
            {view.existingApplication ? (
              <a
                className="button secondary"
                href={awsStackConsoleURL(context.region, "MultiAgentReviewer")}
                target="_blank"
                rel="noopener noreferrer"
              >
                <span>
                  Open the MultiAgentReviewer stack in AWS{" "}
                  <span aria-hidden="true">↗</span>
                </span>
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            ) : (
              stackLink
            )}
          </div>
        )
      )}
      {handoff && (
        <div className="journey-actions">
          <button
            className="button"
            disabled={opening || (!ready && !paused)}
            aria-describedby={
              ready || paused
                ? undefined
                : launch
                  ? "install-continue-note"
                  : "install-handoff-fallback"
            }
            onClick={open}
          >
            {opening
              ? "Opening AWS…"
              : stage === "confirm_installation"
                ? "Continue ↗"
                : "Continue to GitHub setup ↗"}
          </button>
          {ready && !opening && (
            <p className="quiet-note">
              Next, continue in your private MAR dashboard in AWS account{" "}
              {context.accountId}. Your setup progress continues there.
            </p>
          )}
          {opening && (
            <p role="status">
              Opening your MAR installation in your AWS account. This may take a
              few seconds.
            </p>
          )}
          {!ready && !paused && launch && (
            <p id="install-continue-note">
              Continue opens your private setup page in AWS when its link
              arrives here.
            </p>
          )}
          {!ready && !paused && !launch && (
            <p className="disabled-hint">
              Direct link unavailable in this tab — use Open the setup stack in
              AWS below.
            </p>
          )}
        </div>
      )}
      {waiting && !late && (
        <p className="quiet-note" role="status">
          Waiting for AWS to send your private setup link. This page checks
          automatically.
        </p>
      )}
      {/* The late-link notice belongs to a fresh GitHub setup report; a stale
          or failed check keeps its timer but shows its own explanation. */}
      {(invalid || lapsed || (late && handoff) || (handoff && !launch)) && (
        <div
          id="install-handoff-fallback"
          className="notice journey-notice"
          role={invalid || lapsed ? "alert" : "status"}
        >
          <p>
            {lapsed
              ? "Your private setup link expired before it opened, so this page won’t open it."
              : invalid
                ? "MAR couldn’t verify the AWS setup link for this browser, so it won’t open it."
                : late
                  ? "Your private setup link hasn’t arrived yet. This page keeps checking."
                  : "For security, the direct setup link only works in the browser tab where you started."}{" "}
            Open the setup stack in AWS, go to <strong>Outputs</strong>, and
            choose the <strong>ContinueSetup</strong> link.
          </p>
          <div className="journey-actions">{stackLink}</div>
        </div>
      )}
      <RefreshStatus
        refreshing={status.refreshing}
        clock={clock}
        automatic={!paused && progress?.stage !== "aws_complete"}
        onRefresh={status.refresh}
      />
    </Journey>
  );
}
