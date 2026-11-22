#!/usr/bin/env node
import { App, Tags } from 'aws-cdk-lib';
import { EdgeStack } from './edge.js';
import { FileshareStack } from './fileshare.js';
import { GitHubAccessStack } from './github.js';

const app = new App();
const account = process.env.CDK_DEFAULT_ACCOUNT;
if (!account) throw new Error('Set AWS_PROFILE for CDK, or CDK_DEFAULT_ACCOUNT for offline synthesis.');
new GitHubAccessStack(app, 'FileshareGitHubAccess', { env: { account, region: 'eu-central-1' } });
const edge = new EdgeStack(app, 'FileshareEdge', {
  env: { account, region: 'us-east-1' }, crossRegionReferences: true,
});
new FileshareStack(app, 'Fileshare', {
  env: { account, region: 'eu-central-1' }, crossRegionReferences: true, terminationProtection: true,
  certificate: edge.certificate, webAclArn: edge.webAcl.attrArn,
  alertEmail: app.node.tryGetContext('alertEmail') as string | undefined,
  auditLogs: app.node.tryGetContext('auditLogs') === true || app.node.tryGetContext('auditLogs') === 'true',
});
Tags.of(app).add('Application', 'fileshare');
