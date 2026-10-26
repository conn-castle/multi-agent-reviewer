import { useEffect, useState } from "react";
import { estimatedProgress } from "../../lib/estimated-progress";

// AWS documents that an auto-paused Aurora Serverless v2 instance typically
// resumes in about 15 seconds (longer after more than a day paused):
// https://docs.aws.amazon.com/AmazonRDS/latest/AuroraUserGuide/aurora-serverless-v2-auto-pause.html
// The bar uses that as its estimate; only a confirmed history read ends it.
const TYPICAL_STARTUP_SECONDS = 15;

export function InfrastructureStartup({ started }: { started: number }) {
  const [now, setNow] = useState(() => performance.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(performance.now()), 1000);
    return () => clearInterval(timer);
  }, []);
  const elapsed = Math.max(0, (now - started) / 1000);
  const progress = estimatedProgress(elapsed, TYPICAL_STARTUP_SECONDS);
  return (
    <section
      className="infrastructure-startup"
      aria-label="Infrastructure startup"
    >
      <div className="heading-eyebrow">YOUR AWS INFRASTRUCTURE</div>
      <h3>Starting your infrastructure</h3>
      <p>
        This installation is configured to minimize ongoing costs by pausing
        idle infrastructure.
      </p>
      <div
        className="infrastructure-startup-bar"
        role="progressbar"
        aria-label="Estimated infrastructure startup progress"
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(progress * 100)}
        aria-valuetext="Estimated progress; waiting for the infrastructure to be ready"
      >
        <span style={{ width: `${progress * 100}%` }} />
      </div>
      <p className="infrastructure-startup-status" role="status">
        {elapsed < TYPICAL_STARTUP_SECONDS
          ? `Usually about ${TYPICAL_STARTUP_SECONDS} seconds. This page will update automatically.`
          : "Taking a little longer. Your infrastructure is still starting up."}
      </p>
    </section>
  );
}
