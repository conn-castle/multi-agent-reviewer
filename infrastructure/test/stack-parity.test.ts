import manifest from "./stack-parity-manifest.json";
import { synthRelease } from "./synth";

const byLogicalId = ([a]: string[], [b]: string[]) => a.localeCompare(b);
// The canary only adds resources; its parameters and outputs match the default.
const expectedManifests = {
  default: manifest.default,
  canary: {
    ...manifest.default,
    resources: [
      ...manifest.default.resources,
      ...manifest.canaryAdditionalResources,
    ].sort(byLogicalId),
  },
};

test.each([
  { canary: false, mode: "default" as const },
  { canary: true, mode: "canary" as const },
])(
  "split ReviewerStack preserves 100% logical-ID, parameter, and output parity ($mode)",
  ({ canary, mode }) => {
    const template = synthRelease(
      canary ? { resumeCanaryRepository: "owner/name" } : {},
    ).application;
    const resources = Object.entries(template.Resources as Record<string, any>)
      .map(([id, resource]) => [id, resource.Type])
      .sort(byLogicalId);
    const expected = expectedManifests[mode];
    expect(resources).toEqual(expected.resources);
    expect(Object.keys(template.Parameters ?? {}).sort()).toEqual(
      expected.parameters,
    );
    expect(Object.keys(template.Outputs ?? {}).sort()).toEqual(
      expected.outputs,
    );
    expect(resources.length).toBeLessThanOrEqual(500);
    expect(Buffer.byteLength(JSON.stringify(template), "utf8")).toBeLessThan(
      1_000_000,
    );
  },
);
