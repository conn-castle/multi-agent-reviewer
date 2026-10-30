"use client";

import { useEffect, useState } from "react";
import { readJSONResponse } from "../lib/client-response";
import {
  isInstallationSelection,
  awsRegions,
  awsStackConsoleURL,
  type InstallationSelection,
} from "../lib/installation-selection";

type Setup = {
  id: string;
  revision: number;
  status: string;
  selection: InstallationSelection | null;
  label: string;
  aws_reported: boolean;
  created_at: string;
};

export default function InstallationCleanup({ id }: { id: string }) {
  const [savedSetup, setSetup] = useState<Setup | null>(null),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [confirmed, setConfirmed] = useState(false),
    [awsStarted, setAWSStarted] = useState("unsure"),
    [retry, setRetry] = useState(0),
    [region, setRegion] = useState("");
  const setup = savedSetup?.id === id ? savedSetup : null;
  useEffect(() => {
    setConfirmed(false);
    const controller = new AbortController();
    void fetch(`/api/account/installations/${id}/cleanup`, {
      cache: "no-store",
      signal: AbortSignal.any([controller.signal, AbortSignal.timeout(15_000)]),
    })
      .then((response) =>
        readJSONResponse(
          response,
          "We couldn’t load this saved setup.",
          (value) =>
            value.id === id &&
            typeof value.aws_reported === "boolean" &&
            Number.isSafeInteger(value.revision) &&
            ["unlinked", "pending", "removed"].includes(value.status) &&
            (isInstallationSelection(value.selection) ||
              (value.selection === null &&
                typeof value.label === "string" &&
                value.label.trim())) &&
            typeof value.created_at === "string" &&
            Number.isFinite(Date.parse(value.created_at)),
        ),
      )
      .then((value) => setSetup(value))
      .catch((failure) => {
        if (!controller.signal.aborted) setError(failure.message);
      });
    return () => controller.abort();
  }, [id, retry]);
  async function remove() {
    if (!setup || busy || !confirmed) return;
    setBusy(true);
    setError("");
    try {
      const response = await fetch("/api/account/installations/remove", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          installation_id: id,
          revision: setup.revision,
          confirmed: true,
        }),
        signal: AbortSignal.timeout(30_000),
      });
      await readJSONResponse(
        response,
        "We couldn’t confirm removal. Refresh this setup before trying again.",
        (value) => Array.isArray(value.installations),
      );
      setSetup({ ...setup, status: "removed" });
    } catch (failure) {
      setError(
        failure instanceof Error
          ? failure.message
          : "We couldn’t confirm removal. Refresh this setup before trying again.",
      );
    } finally {
      setBusy(false);
    }
  }
  const context = setup?.selection;
  return (
    <section className="setup installation-setup installation-cleanup">
      <a className="back" href="/account#installations">
        ← Your installations
      </a>
      <span className="mini-label">A fresh start</span>
      <h1>
        {setup?.status === "removed"
          ? "Setup removed from MAR."
          : "Clean up an unfinished setup."}
      </h1>
      <p className="lead">
        {setup?.status === "removed"
          ? "Your saved entry has been removed. Keep these instructions open if you still need to clean up AWS."
          : "We’ll help you find and remove anything created in AWS, then clear the saved setup from MAR."}
      </p>
      {error && (
        <div className="install-request-error" role="alert">
          <p>{error}</p>
          <button
            className="button secondary"
            disabled={busy}
            onClick={() => {
              setError("");
              setRetry(retry + 1);
            }}
          >
            Refresh saved setup
          </button>
        </div>
      )}
      {!setup && !error && <p role="status">Loading your saved setup…</p>}
      {setup && (
        <>
          {context ? (
            <dl
              className="install-wizard-context"
              aria-label="Cleanup destination"
            >
              <div>
                <dt>AWS account</dt>
                <dd>{context.awsAccountId}</dd>
              </div>
              <div>
                <dt>Region</dt>
                <dd>{context.region}</dd>
              </div>
              <div>
                <dt>GitHub setup administrator</dt>
                <dd>@{context.administrator.login}</dd>
              </div>
            </dl>
          ) : (
            <div className="installation-access">
              <h2>{setup.label}</h2>
              <p>
                This older setup has no saved AWS destination. Sign in to the
                AWS account originally used for this setup and check the account
                ID in the AWS account menu before following the cleanup guide.
              </p>
              <label htmlFor="cleanup-region">
                Which AWS region did you use?
              </label>
              <select
                id="cleanup-region"
                value={region}
                onChange={(event) => setRegion(event.target.value)}
              >
                <option value="" disabled>
                  Choose your AWS region
                </option>
                {awsRegions.map((value) => (
                  <option key={value}>{value}</option>
                ))}
              </select>
            </div>
          )}
          <div className="cleanup-layout">
            <div>
              {setup.aws_reported && setup.status !== "removed" && (
                <p>
                  AWS reported progress for this setup. Follow these cleanup
                  steps before starting again.
                </p>
              )}
              {setup.status !== "removed" && context && !setup.aws_reported && (
                <fieldset className="cleanup-started">
                  <legend>Did you choose Create stack in AWS?</legend>
                  {[
                    ["no", "No, I only opened AWS"],
                    ["yes", "Yes"],
                    ["unsure", "I’m not sure"],
                  ].map(([value, label]) => (
                    <label className="confirm" key={value}>
                      <input
                        type="radio"
                        name="aws-started"
                        value={value}
                        checked={awsStarted === value}
                        onChange={() => setAWSStarted(value)}
                      />
                      <span>{label}</span>
                    </label>
                  ))}
                </fieldset>
              )}
              {awsStarted === "no" &&
              context &&
              !setup.aws_reported &&
              setup.status !== "removed" ? (
                <div className="cleanup-no-resources">
                  <h2>You can remove this saved setup.</h2>
                  <p>
                    Opening AWS doesn’t create resources. If you didn’t choose
                    Create stack, there’s nothing from this setup to delete in
                    AWS.
                  </p>
                </div>
              ) : (
                <>
                  <p>
                    {context ? (
                      <>
                        Use account <strong>{context.awsAccountId}</strong> in{" "}
                        <strong>{context.region}</strong>.{" "}
                      </>
                    ) : (
                      <>
                        Use the AWS account and region selected for this
                        installation.{" "}
                      </>
                    )}
                    Delete only resources belonging to this setup. If another
                    MAR installation already exists in this AWS account, keep it
                    and remove only this saved entry.
                  </p>
                  <ol className="cleanup-steps">
                    <li>
                      <h2>Find the setup and stop its work</h2>
                      {!context && (
                        <p>
                          Installation progress has not reported an AWS setup.
                          Check the selected account before removing resources.
                        </p>
                      )}
                      <p>
                        Open{" "}
                        <strong>
                          {context
                            ? "MultiAgentReviewerSetup"
                            : "MultiAgentReviewer"}
                        </strong>{" "}
                        in CloudFormation. If it doesn’t exist, check for{" "}
                        {context && (
                          <>
                            <strong>MultiAgentReviewer</strong> and{" "}
                          </>
                        )}
                        <strong>MarAssets</strong> too. If none exist and no MAR
                        resources were created,{" "}
                        {setup.status === "removed"
                          ? "AWS cleanup is complete."
                          : "skip to removing the saved setup below."}
                      </p>
                      {(context?.region || region) && (
                        <a
                          className="button secondary"
                          href={awsStackConsoleURL(
                            context?.region || region,
                            context
                              ? "MultiAgentReviewerSetup"
                              : "MultiAgentReviewer",
                          )}
                          target="_blank"
                          rel="noopener noreferrer"
                        >
                          {context
                            ? "Open the setup stack in AWS ↗"
                            : "Open the application stack in AWS ↗"}
                        </a>
                      )}
                      {context && (
                        <details>
                          <summary>Stop a setup that started running</summary>
                          <p>
                            In the setup stack’s <strong>Resources</strong>,
                            open its EventBridge reporting rule and disable it.
                            Open the reporting Lambda function, choose{" "}
                            <strong>Configuration → Concurrency → Edit</strong>,
                            and set reserved concurrency to <strong>0</strong>.
                            Wait at least 90 seconds for an invocation already
                            running to finish.
                          </p>
                          <p>
                            From the setup stack’s{" "}
                            <strong>Outputs → Workflow</strong>, open Step
                            Functions and stop any running installation
                            execution. In CodeBuild, stop in-progress builds for{" "}
                            <strong>MultiAgentReviewerInstaller</strong>.
                            Confirm the executions and builds have stopped
                            before deleting resources. If a stack operation is
                            still in progress, wait for CloudFormation to
                            settle.
                          </p>
                        </details>
                      )}
                    </li>
                    <li>
                      <h2>Delete the MAR stacks</h2>
                      <p>
                        Before deleting, keep a copy of each stack’s{" "}
                        <strong>Resources</strong> list, including its physical
                        resource IDs. Some resources are deliberately retained
                        and need the next step.
                      </p>
                      <p>
                        If the application stack created an Aurora database,
                        remove that database before deleting the stack: turn off
                        the cluster’s deletion protection, delete its DB
                        instances, then delete the cluster. Choose whether to
                        keep a final snapshot and save any data you need first.
                        Wait for deletion to finish so its network interfaces
                        release the stack’s security group and subnets.
                      </p>
                      <p>
                        Delete <strong>MultiAgentReviewer</strong>, then{" "}
                        <strong>MarAssets</strong>
                        {context && (
                          <>
                            , then <strong>MultiAgentReviewerSetup</strong>
                          </>
                        )}
                        . Skip stacks that weren’t created. Wait for each
                        deletion to finish before moving on.
                      </p>
                      <p>
                        If deletion fails, open <strong>Events</strong> and
                        resolve the named resource.{" "}
                        <a
                          href="https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-console-delete-stack.html"
                          target="_blank"
                          rel="noopener noreferrer"
                        >
                          AWS’s stack deletion guide ↗
                        </a>
                      </p>
                    </li>
                    <li>
                      <h2>Remove resources AWS kept</h2>
                      <p>
                        A deleted stack doesn’t mean everything is gone. In
                        CloudFormation, show deleted stacks and inspect{" "}
                        <strong>Resources</strong> for{" "}
                        <strong>DELETE_SKIPPED</strong>. Use the physical IDs
                        you saved to find those exact resources.
                      </p>
                      <details>
                        <summary>Checklist for retained MAR resources</summary>
                        <ul>
                          <li>
                            <strong>S3 buckets:</strong> empty the bucket,
                            including object versions and delete markers, then
                            delete it.
                          </li>
                          <li>
                            <strong>ECR repositories:</strong> delete their
                            images and repositories.
                          </li>
                          <li>
                            <strong>
                              DynamoDB tables and EFS file systems:
                            </strong>{" "}
                            delete them when you no longer need their saved
                            configuration, credentials or history.
                          </li>
                          <li>
                            <strong>Aurora databases:</strong> turn off deletion
                            protection, delete retained DB instances and the
                            cluster, and review whether to keep a final
                            snapshot. Snapshots and retained databases can incur
                            charges. Remove the associated Secrets Manager
                            secret when no longer needed.
                          </li>
                          <li>
                            <strong>SQS queues:</strong> delete the retained
                            review-status queue and dead-letter queue using
                            their saved physical IDs.
                          </li>
                          <li>
                            <strong>Installer controls:</strong> delete retained
                            Lambda functions, EventBridge rules, Step Functions
                            workflows and CodeBuild projects listed for these
                            stacks.
                          </li>
                          <li>
                            <strong>Parameter Store:</strong> remove parameters
                            for this installation under{" "}
                            <code>/multi-agent-reviewer/</code>, including
                            setup, management, licensing and GitHub App
                            credentials. Check ownership before deleting a
                            parameter.
                          </li>
                          <li>
                            <strong>IAM:</strong> delete retained roles and
                            their policies from the saved resource list.
                            {context && (
                              <>
                                {" "}
                                After all installation work and MAR stacks are
                                gone, remove this installation’s{" "}
                                <strong>
                                  MultiAgentReviewerInstallation
                                </strong>{" "}
                                and{" "}
                                <strong>
                                  MultiAgentReviewerInstallerControl
                                </strong>{" "}
                                roles. Their fixed names block a fresh setup in
                                this AWS account until they are removed.
                              </>
                            )}
                          </li>
                        </ul>
                        <p>
                          You may keep CloudWatch logs for troubleshooting; they
                          aren’t required for a fresh installation. Retained
                          storage and logs may continue to incur AWS charges.
                        </p>
                      </details>
                    </li>
                    <li>
                      <h2>If you created a GitHub App</h2>
                      <p>
                        If you won’t reuse it, delete that App from its owner’s
                        GitHub developer settings. Removing the saved setup from
                        MAR doesn’t delete the GitHub App.
                      </p>
                    </li>
                  </ol>
                  <p className="quiet-note">
                    Not sure which resources belong to this setup?{" "}
                    <a
                      href="/contact"
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      Contact us
                    </a>{" "}
                    with your AWS account ID and region before deleting
                    anything.
                  </p>
                </>
              )}
              {setup.status !== "removed" ? (
                <section
                  className="cleanup-remove"
                  aria-labelledby="remove-setup-title"
                >
                  <h2 id="remove-setup-title">
                    Remove the saved setup from MAR
                  </h2>
                  <p>
                    This removes the entry from your MAR account. It doesn’t
                    delete or stop anything in AWS, change your other
                    installations, or reset your trial. Any work already running
                    in AWS continues until you stop it using the steps above.
                  </p>
                  <label className="confirm">
                    <input
                      type="checkbox"
                      checked={confirmed}
                      disabled={busy}
                      onChange={(event) => setConfirmed(event.target.checked)}
                    />
                    <span>
                      I understand that I’m responsible for cleaning up any AWS
                      resources created for this setup.
                    </span>
                  </label>
                  <button
                    className="button"
                    disabled={!confirmed || busy}
                    onClick={() => void remove()}
                  >
                    {busy ? "Removing setup…" : "Remove setup from MAR"}
                  </button>
                </section>
              ) : (
                <div className="cleanup-remove" role="status">
                  <p>
                    You can return to these cleanup instructions using this
                    page’s link. Start a new setup after AWS cleanup is
                    complete.
                  </p>
                  <a className="button" href="/account#installations">
                    Back to your installations
                  </a>
                </div>
              )}
            </div>
            <aside className="summary">
              <h2>Keep what you need.</h2>
              <p>
                Cleaning up AWS removes this installation’s resources and saved
                data. Save any logs or configuration you want before deleting
                them.
              </p>
              <p>
                MAR can remove its saved setup record. AWS resource deletion
                happens in your AWS account, under your control.
              </p>
              {setup.status !== "removed" && (
                <a href={`/install?installation=${id}&step=continue`}>
                  Continue this setup instead →
                </a>
              )}
            </aside>
          </div>
        </>
      )}
    </section>
  );
}
