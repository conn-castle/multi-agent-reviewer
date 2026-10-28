export type InstallationSelection = {
  administrator: { id: number; login: string };
  awsAccountId: string;
  region: string;
};

// Regions offered for installation and for finding an existing stack.
export const awsRegions = [
  "us-east-1",
  "us-east-2",
  "us-west-2",
  "eu-west-1",
  "eu-central-1",
  "ap-south-1",
  "ap-southeast-2",
];

export function awsSetupConsoleURL(region: string) {
  return awsStackConsoleURL(region, "MultiAgentReviewerSetup");
}

// CloudFormation's active stack list in the region, filtered to one stack name.
export function awsStackConsoleURL(region: string, stackName: string) {
  if (!/^(us|eu|ap|sa|ca|me|af|il|mx)-[a-z]+-\d+$/.test(region))
    throw new Error("Choose the AWS region where you started installation.");
  const url = new URL(
    `https://${region}.console.aws.amazon.com/cloudformation/home`,
  );
  url.searchParams.set("region", region);
  url.hash = `/stacks?${new URLSearchParams({
    filteringText: stackName,
    filteringStatus: "active",
    viewNested: "true",
  })}`;
  return url.href;
}

export function isInstallationSelection(
  value: unknown,
): value is InstallationSelection {
  const selection = value as Partial<InstallationSelection> | null;
  return Boolean(
    selection &&
    typeof selection === "object" &&
    typeof selection.awsAccountId === "string" &&
    /^\d{12}$/.test(selection.awsAccountId) &&
    typeof selection.region === "string" &&
    awsRegions.includes(selection.region) &&
    selection.administrator &&
    Number.isSafeInteger(selection.administrator.id) &&
    selection.administrator.id > 0 &&
    typeof selection.administrator.login === "string" &&
    /^[a-z\d](?:[a-z\d-]{0,37}[a-z\d])?$/i.test(
      selection.administrator.login,
    ) &&
    !selection.administrator.login.includes("--"),
  );
}

// DescribeStacks accepts an active stack's name as its identifier. Open the
// Outputs tab so older installations can recover their ManagementUrl.
export function awsStackOutputsURL(region: string, stackName: string) {
  const url = new URL(awsStackConsoleURL(region, stackName));
  url.hash = `/stacks/outputs?${new URLSearchParams({ stackId: stackName })}`;
  return url.href;
}
