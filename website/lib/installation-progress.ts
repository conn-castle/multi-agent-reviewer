import failures from "../../internal/branding/assets/installation-failures.json" with { type: "json" };

export type InstallationFailure = keyof typeof failures;
export const installationFailures = failures;
export const isInstallationFailure = (
  value: unknown,
): value is InstallationFailure =>
  typeof value === "string" && Object.hasOwn(failures, value);

// Only successful AWS milestones or a phase-specific failure can confirm a
// completed step. The retained checkpoint survives a stop, heartbeat or retry.
export function confirmedInstallationSteps(progress: {
  stage: string;
  reason?: InstallationFailure;
  completed_steps?: number;
}) {
  if (
    progress.completed_steps !== undefined &&
    (!Number.isInteger(progress.completed_steps) ||
      progress.completed_steps < 1 ||
      progress.completed_steps > 3)
  )
    throw new Error("Saved installation checkpoint is invalid.");
  const reported: Record<string, number> = {
    github_setup: 1,
    github_connecting: 1,
    confirm_installation: 2,
    completing: 2,
    aws_complete: 3,
  };
  return Math.max(
    progress.completed_steps ?? 0,
    reported[progress.stage] ?? 0,
    progress.stage === "needs_attention" && progress.reason
      ? failures[progress.reason].completed
      : 0,
  );
}
