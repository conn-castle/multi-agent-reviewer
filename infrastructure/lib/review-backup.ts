import { Fn } from "aws-cdk-lib";

export function reviewBackupVaultName(bucketName: string): string {
  // The installed role covers mar-auth-*. Both stacks can derive the name from the bucket's unique suffix, including on reinstall.
  return Fn.join("", ["mar-auth-s3-", Fn.select(2, Fn.split("-", bucketName))]);
}
