import * as cdk from "aws-cdk-lib";
import * as ec2 from "aws-cdk-lib/aws-ec2";

export interface NetworkResources {
  vpc: ec2.Vpc;
  prepareSg: ec2.SecurityGroup;
  modelSg: ec2.SecurityGroup;
  publishSg: ec2.SecurityGroup;
  efsSg: ec2.SecurityGroup;
  auroraSg: ec2.SecurityGroup;
}

export function createNetwork(scope: cdk.Stack): NetworkResources {
  const vpc = new ec2.Vpc(scope, "Vpc", {
    availabilityZones: [
      cdk.Fn.select(0, cdk.Fn.getAzs(scope.region)),
      cdk.Fn.select(1, cdk.Fn.getAzs(scope.region)),
    ],
    natGateways: 0,
    subnetConfiguration: [
      { name: "Public", subnetType: ec2.SubnetType.PUBLIC, cidrMask: 24 },
      {
        name: "Isolated",
        subnetType: ec2.SubnetType.PRIVATE_ISOLATED,
        cidrMask: 24,
      },
    ],
    gatewayEndpoints: {
      S3: { service: ec2.GatewayVpcEndpointAwsService.S3 },
    },
  });

  const prepareSg = taskSecurityGroup(scope, "PrepareSg", vpc);
  const modelSg = taskSecurityGroup(scope, "ModelSg", vpc);
  const publishSg = taskSecurityGroup(scope, "FinalizerSg", vpc);
  const efsSg = new ec2.SecurityGroup(scope, "EfsSg", {
    vpc,
    allowAllOutbound: true,
    description: "EFS auth",
  });
  efsSg.addIngressRule(modelSg, ec2.Port.tcp(2049), "model tasks");
  const auroraSg = new ec2.SecurityGroup(scope, "AuroraSg", {
    vpc,
    allowAllOutbound: true,
    description: "Aurora",
  });
  auroraSg.addIngressRule(publishSg, ec2.Port.tcp(5432), "finalizer");

  return { vpc, prepareSg, modelSg, publishSg, efsSg, auroraSg };
}

function taskSecurityGroup(
  scope: cdk.Stack,
  id: string,
  vpc: ec2.Vpc,
): ec2.SecurityGroup {
  return new ec2.SecurityGroup(scope, id, {
    vpc,
    allowAllOutbound: true,
    description: id,
    allowAllIpv6Outbound: true,
  });
}
