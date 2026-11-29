import * as cdk from "aws-cdk-lib";
import { Template } from "aws-cdk-lib/assertions";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { releaseStacks } from "../lib/release";
import manifest from "./stack-parity-manifest.json";

const productionContext = JSON.parse(
  readFileSync(resolve(__dirname, "../cdk.json"), "utf8"),
).context;

function synth(canary: boolean) {
  const app = new cdk.App({
    analyticsReporting: false,
    context: {
      ...productionContext,
      "aws:cdk:enable-path-metadata": false,
      "aws:cdk:enable-asset-metadata": false,
      ...(canary ? { resumeCanaryRepository: "owner/name" } : {}),
    },
  });
  return Template.fromStack(releaseStacks(app).reviewer).toJSON();
}

test.each([
  { canary: false, mode: "default" as const },
  { canary: true, mode: "canary" as const },
])(
  "split ReviewerStack preserves 100% logical-ID, parameter, and output parity ($mode)",
  ({ canary, mode }) => {
    const template = synth(canary);
    const resources = Object.entries(template.Resources as Record<string, any>)
      .map(([id, resource]) => [id, resource.Type])
      .sort(([a], [b]) => a.localeCompare(b));
    const expected = manifest[mode];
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
