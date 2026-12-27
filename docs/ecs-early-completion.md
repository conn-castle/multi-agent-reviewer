# Native ECS early completion

Review, Normalize, and Consolidate retain `ecs:runTask.sync` for launch, prestart
reconciliation, branch catches and best-effort cancellation until completion.
The root host receives `Task.Token` in a separate environment override. After
the native session finishes, root verifies whole native UID termination,
including processes that escaped with `setsid`, and the exact immutable results.
It sends a domain-separated private token-hash capability and its task ARN to
the completion broker, a function of the review-status Lambda package.

The broker independently reads canonical ECS overrides, checks the task,
cluster, execution Group and request/attempt against the verified execution
schedule, task definition and pinned image digest, and reloads the exact results.
For Review, the 256 MiB completion Lambda streams the gzip result and verifies
the embedded native artifact digest and gzip trailer.
It also streams Normalize and Consolidate results, verifies their embedded
member digests and revalidates the findings and consolidated review before
signalling. The callback digest binds the selected immutable commits.
Only then does it send `SendTaskSuccess`, with a small token-free task/result
identity. Failure and skip are legitimate committed outcomes; missing results,
a zero native exit, or artifact presence alone are not completion authority.
The root capability proves participation by the trusted host.

Native processes receive a closed environment with neither token nor capability.
Task roles can invoke only this exact broker and have no callback, history or
DescribeTasks permissions. They can still access task-role credentials and
their existing artifact prefixes: this does not establish a general hostile
native sandbox. The existing credential and outbound-network boundary remains.

After callback acceptance, AWS stops monitoring the job. Native descendants
must already be dead; the remaining root exits under a hard timer bounded by
the original stage entry and original execution start plus 3,600 seconds.
It also honors `MAR_EXECUTION_DEADLINE`. Model work retains its
30-minute bound. Missing or failed broker delivery is explicit and exits nonzero
through the existing finite `.sync` failure/fallback path. No launch controller,
callback registry, token generation, ownership mirror or sweeper is introduced.

Early `TaskSucceeded` contains the callback payload, which can arrive before
the task stops. The independent review recorder validates the ECS STOPPED
event and writes `ecs-stop-reports/<sha256(task ARN)>.json`. The EventBridge
`ecs-stopped` handler independently logs qualifying kills. Recovery checks
the retained stop report for a valid stop code. It also checks workflow
termination and the active task inventory. A fresh task can be confirmed by
live ECS while its report is queued. When ECS returns `MISSING`, missing or
invalid durable proof can leave Resume blocked.

## Operational failure paths

The broker accepts only the exact task-definition revisions and pinned images
in its deployed configuration. Registering a revision alone does not authorize
completion: update the stack and its broker configuration together. The STOPPED
observer accepts delayed events from older revisions of the configured task
families and emits screened stop diagnostics.

The recorder separately writes stop reports keyed by the task ARN's SHA-256.
`taskproof.ValidReportStopCode` recognizes seven codes: `TaskFailedToStart`,
`EssentialContainerExited`, `UserInitiated`, `ServiceSchedulerInitiated`,
`SpotInterruption`, `TerminationNotice`, and `InfrastructureHealth`. The
recorder marks any other code `invalid` in the report's unavailable fields.
Recovery cannot use a report with an invalid code as stop proof.

The hard hour cutoff has no extra runtime or commit grace. A late-starting task
reports the classified original execution deadline before callback setup. A hard
exit can leave a missing attempt. If whole native termination cannot be verified,
root does not publish an immutable canonical attempt or send a callback. Existing
`.sync` catches, launch reconciliation and STOPPED/history evidence remain the
finite failure path; missing committed output remains explicit. A failure record
must never imply native termination while processes can still write artifacts.

## Trusted history-reader boundary

Raw tokens necessarily appear in AWS TaskScheduled parameters, TaskSubmitted
overrides and ECS failure causes. Principals allowed to read ECS overrides or
Step Functions execution history are trusted callback custodians during the
open stage: administrators, workflow/reconciliation/reporting/recovery and
installer roles. Execution history is not a safe artifact to export verbatim.
CloudWatch workflow execution-data logging is not enabled by this change.

Retained workflow history uses the existing timestamp/type/state allowlist.
Provider reconciliation screens the token override and copies in reasons before
building evidence; normalization failure evidence applies the same screening.
Malformed causes naming the token/capability are withheld. Root/broker errors,
reports, GitHub output and STOPPED records never include tokens or capabilities.
Broker invocation payloads are sensitive trusted traffic and must not be logged.

Failure projection discovers credential values from the token override and
capability fields, then screens copies. JSON parsing alone cannot identify an
arbitrary value-only string as a task token; raw history remains trusted traffic.

The ECS `.sync` early-completion behavior was established by the parent's live
AWS probe before this implementation. That probe is architecture evidence,
not deployed qualification of this candidate. Candidate image, deployed fixture,
canonical qualification and external code review are separate parent gates.
