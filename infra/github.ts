import { CfnOutput, Duration, Stack, type StackProps } from 'aws-cdk-lib';
import * as iam from 'aws-cdk-lib/aws-iam';
import type { Construct } from 'constructs';

export class GitHubAccessStack extends Stack {
  constructor(scope: Construct, id: string, props: StackProps) {
    super(scope, id, props);
    // The account already has this provider; do not take ownership of or replace it.
    const providerArn = `arn:${this.partition}:iam::${this.account}:oidc-provider/token.actions.githubusercontent.com`;
    const role = new iam.Role(this, 'DeployRole', {
      roleName: 'FileshareGitHubDeploy', maxSessionDuration: Duration.hours(1),
      assumedBy: new iam.FederatedPrincipal(providerArn, { StringEquals: {
        'token.actions.githubusercontent.com:aud': 'sts.amazonaws.com',
        'token.actions.githubusercontent.com:sub': 'repo:koplas@54645365/serverless-fileshare@1467477508:ref:refs/heads/main',
      } }, 'sts:AssumeRoleWithWebIdentity'),
      description: 'Main-branch GitHub Actions access to the two CDK bootstrap environments for fileshare.',
    });
    const regions = ['eu-central-1', 'us-east-1'];
    role.addToPolicy(new iam.PolicyStatement({
      actions: ['sts:AssumeRole'],
      resources: regions.flatMap(region => ['deploy', 'file-publishing', 'lookup'].map(kind =>
        `arn:${this.partition}:iam::${this.account}:role/cdk-hnb659fds-${kind}-role-${this.account}-${region}`)),
    }));
    role.addToPolicy(new iam.PolicyStatement({
      actions: ['cloudformation:DescribeStacks'],
      resources: regions.flatMap(region => ['CDKToolkit', 'Fileshare', 'FileshareEdge'].map(name =>
        `arn:${this.partition}:cloudformation:${region}:${this.account}:stack/${name}/*`)),
    }));
    role.addToPolicy(new iam.PolicyStatement({ actions: ['ssm:GetParameter'],
      resources: regions.map(region => `arn:${this.partition}:ssm:${region}:${this.account}:parameter/cdk-bootstrap/hnb659fds/version`),
    }));
    new CfnOutput(this, 'DeploymentRoleArn', { value: role.roleArn });
  }
}
