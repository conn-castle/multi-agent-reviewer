// The walkthrough's time estimate: advance normally through 75%, then slow
// down over the remaining headroom. Only a confirmed result completes a task.
export function estimatedProgress(elapsed: number, typical: number): number {
  const budget = typical * 1.5;
  return Math.min(
    0.98,
    elapsed <= typical * 0.75
      ? elapsed / typical
      : 0.75 +
          0.23 *
            Math.min(1, (elapsed - typical * 0.75) / (budget - typical * 0.75)),
  );
}
