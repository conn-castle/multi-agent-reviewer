import manifest from "./stack-parity-manifest.json";
import { synthRelease } from "./synth";

const { resources: base, parameters, outputs } = manifest.default;
const byLogicalId = ([a]: string[], [b]: string[]) => a.localeCompare(b);

test.each(["default", "canary"])(
  "split ReviewerStack preserves 100% logical-ID, parameter, and output parity (%s)",
  (mode) => {
    const canary = mode === "canary";
    const template = synthRelease(
      canary ? { resumeCanaryRepository: "owner/name" } : {},
    ).application;
    const resources = Object.entries(template.Resources as Record<string, any>)
      .map(([id, resource]) => [id, resource.Type])
      .sort(byLogicalId);
    const expected = canary
      ? [...base, ...manifest.canaryAdditionalResources].sort(byLogicalId)
      : base;
    expect(resources).toEqual(expected);
    expect(Object.keys(template.Parameters ?? {}).sort()).toEqual(parameters);
    expect(Object.keys(template.Outputs ?? {}).sort()).toEqual(outputs);
    expect(resources.length).toBeLessThanOrEqual(500);
    expect(Buffer.byteLength(JSON.stringify(template), "utf8")).toBeLessThan(
      1_000_000,
    );
  },
);
