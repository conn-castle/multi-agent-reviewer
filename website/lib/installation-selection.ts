export type InstallationSelection = {
  administrator: { id: number; login: string };
  awsAccountId: string | null;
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

export function setupStackName(installerInterface = 3) {
  return installerInterface === 1
    ? "MarBrowserSetup"
    : "MultiAgentReviewerSetup";
}

export function awsSetupConsoleURL(region: string, installerInterface = 3) {
  return awsStackConsoleURL(region, setupStackName(installerInterface));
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
