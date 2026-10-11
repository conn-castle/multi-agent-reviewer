import { licensing } from "../lib/licensing-aws.ts";
import { licenseFailureDetails } from "../lib/license-errors.ts";
export async function handler() {
  try {
    const result = await (await licensing()).cleanup();
    console.info(
      JSON.stringify({ event: "license_maintenance_completed", ...result }),
    );
    return result;
  } catch (error) {
    console.error(
      JSON.stringify({
        event: "license_maintenance_failed",
        ...licenseFailureDetails(error),
      }),
    );
    throw new Error(
      "Licensing maintenance failed; retained jobs will be retried.",
    );
  }
}
