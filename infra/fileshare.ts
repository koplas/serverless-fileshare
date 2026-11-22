import { ArnFormat, CfnOutput, CfnParameter, Duration, RemovalPolicy, Stack, type StackProps } from 'aws-cdk-lib';
import * as acm from 'aws-cdk-lib/aws-certificatemanager';
import * as budgets from 'aws-cdk-lib/aws-budgets';
import * as cloudfront from 'aws-cdk-lib/aws-cloudfront';
import * as origins from 'aws-cdk-lib/aws-cloudfront-origins';
import * as cloudtrail from 'aws-cdk-lib/aws-cloudtrail';
import * as cloudwatch from 'aws-cdk-lib/aws-cloudwatch';
import * as actions from 'aws-cdk-lib/aws-cloudwatch-actions';
import * as iam from 'aws-cdk-lib/aws-iam';
import * as kms from 'aws-cdk-lib/aws-kms';
import * as lambda from 'aws-cdk-lib/aws-lambda';
import * as logs from 'aws-cdk-lib/aws-logs';
import * as route53 from 'aws-cdk-lib/aws-route53';
import * as targets from 'aws-cdk-lib/aws-route53-targets';
import * as s3 from 'aws-cdk-lib/aws-s3';
import * as deployment from 'aws-cdk-lib/aws-s3-deployment';
import * as sns from 'aws-cdk-lib/aws-sns';
import * as subscriptions from 'aws-cdk-lib/aws-sns-subscriptions';
import * as scheduler from 'aws-cdk-lib/aws-scheduler';
import * as sqs from 'aws-cdk-lib/aws-sqs';
import * as destinations from 'aws-cdk-lib/aws-lambda-destinations';
import * as events from 'aws-cdk-lib/aws-events';
import * as eventTargets from 'aws-cdk-lib/aws-events-targets';
import type { Construct } from 'constructs';

interface FileshareStackProps extends StackProps {
  certificate: acm.ICertificate;
  webAclArn: string;
  alertEmail?: string;
  auditLogs: boolean;
}

export class FileshareStack extends Stack {
  constructor(scope: Construct, id: string, props: FileshareStackProps) {
    super(scope, id, props);
    const domain = 'send.schwabauer.co';
    const hostedZoneId = new CfnParameter(this, 'HostedZoneId', {
      type: 'String', description: 'Existing public Route 53 hosted zone ID for schwabauer.co.',
      allowedPattern: 'Z[A-Z0-9]+',
    });
    const passwordHash = new CfnParameter(this, 'UploadPasswordSha256', {
      type: 'String', noEcho: true, allowedPattern: '[a-f0-9]{64}',
      description: 'SHA-256 hex of a generated high-entropy shared upload password. Never provide the password itself.',
    });
    const zone = route53.HostedZone.fromHostedZoneAttributes(this, 'Zone', {
      hostedZoneId: hostedZoneId.valueAsString, zoneName: 'schwabauer.co',
    });
    const bucketDefaults = {
      blockPublicAccess: s3.BlockPublicAccess.BLOCK_ALL,
      encryption: s3.BucketEncryption.S3_MANAGED,
      enforceSSL: true,
      objectOwnership: s3.ObjectOwnership.BUCKET_OWNER_ENFORCED,
      versioned: false,
      removalPolicy: RemovalPolicy.RETAIN,
    };
    const accessLogs = new s3.Bucket(this, 'AccessLogs', {
      ...bucketDefaults, lifecycleRules: [{ expiration: Duration.days(30), abortIncompleteMultipartUploadAfter: Duration.days(30) }],
    });
    const files = new s3.Bucket(this, 'Files', {
      ...bucketDefaults,
      serverAccessLogsBucket: accessLogs,
      serverAccessLogsPrefix: 'files/',
      eventBridgeEnabled: true,
      lifecycleRules: [
        { id: 'FileDeletionBackstop', prefix: 'files/', expiration: Duration.days(120), abortIncompleteMultipartUploadAfter: Duration.days(30) },
        { id: 'ExpireSessions', prefix: 'sessions/', expiration: Duration.days(30) },
        { id: 'ExpireCompletionRecords', prefix: 'completed/', expiration: Duration.days(120) },
      ],
      cors: [{ allowedOrigins: [`https://${domain}`], allowedMethods: [s3.HttpMethods.PUT],
        allowedHeaders: ['content-type', 'x-amz-checksum-sha256'],
        exposedHeaders: ['ETag', 'x-amz-checksum-sha256'], maxAge: 3600,
      }],
    });
    const website = new s3.Bucket(this, 'Website', {
      ...bucketDefaults, serverAccessLogsBucket: accessLogs, serverAccessLogsPrefix: 'website/',
    });
    const logGroup = new logs.LogGroup(this, 'ApiLogs', {
      retention: logs.RetentionDays.ONE_MONTH, removalPolicy: RemovalPolicy.RETAIN,
    });
    const cleanupGroup = new scheduler.CfnScheduleGroup(this, 'CleanupSchedules', { name: 'fileshare-cleanup' });
    const cleanupQueue = new sqs.Queue(this, 'CleanupFailures', {
      encryption: sqs.QueueEncryption.SQS_MANAGED, retentionPeriod: Duration.days(14),
      enforceSSL: true,
    });
    const cleanupRole = new iam.Role(this, 'CleanupRole', {
      assumedBy: new iam.ServicePrincipal('scheduler.amazonaws.com', { conditions: {
        StringEquals: { 'aws:SourceAccount': this.account },
        ArnEquals: { 'aws:SourceArn': cleanupGroup.attrArn },
      } }),
    });
    const apiArn = this.formatArn({ service: 'lambda', resource: 'function', resourceName: 'fileshare-api', arnFormat: ArnFormat.COLON_RESOURCE_NAME });
    cleanupRole.addToPolicy(new iam.PolicyStatement({ actions: ['lambda:InvokeFunction'], resources: [apiArn] }));
    cleanupQueue.grantSendMessages(cleanupRole);
    const role = new iam.Role(this, 'ApiRole', { assumedBy: new iam.ServicePrincipal('lambda.amazonaws.com') });
    logGroup.grantWrite(role);
    role.addToPolicy(new iam.PolicyStatement({
      actions: ['s3:GetObject', 's3:PutObject'], resources: [files.arnForObjects('sessions/*'), files.arnForObjects('completed/*')],
    }));
    role.addToPolicy(new iam.PolicyStatement({
      actions: ['s3:GetObject', 's3:PutObject', 's3:DeleteObject', 's3:AbortMultipartUpload', 's3:ListMultipartUploadParts'],
      resources: [files.arnForObjects('files/*')],
    }));
    // Required for a missing key's HeadObject to return 404 instead of AccessDenied.
    role.addToPolicy(new iam.PolicyStatement({ actions: ['s3:ListBucket'], resources: [files.bucketArn] }));
    role.addToPolicy(new iam.PolicyStatement({
      actions: ['scheduler:CreateSchedule'],
      resources: [this.formatArn({ service: 'scheduler', resource: 'schedule', resourceName: `${cleanupGroup.name}/file-*` })],
    }));
    role.addToPolicy(new iam.PolicyStatement({ actions: ['iam:PassRole'], resources: [cleanupRole.roleArn],
      conditions: { StringEquals: { 'iam:PassedToService': 'scheduler.amazonaws.com' } },
    }));
    const api = new lambda.Function(this, 'Api', {
      functionName: 'fileshare-api',
      runtime: lambda.Runtime.PROVIDED_AL2023,
      architecture: lambda.Architecture.ARM_64,
      handler: 'bootstrap', code: lambda.Code.fromAsset('build/lambda'),
      memorySize: 256, timeout: Duration.seconds(30), reservedConcurrentExecutions: 10,
      logGroup, role,
      environment: {
        DATA_BUCKET: files.bucketName, UPLOAD_PASSWORD_SHA256: passwordHash.valueAsString, PUBLIC_ORIGIN: `https://${domain}`,
        CLEANUP_SCHEDULE_GROUP: cleanupGroup.name!, CLEANUP_FUNCTION_ARN: apiArn,
        CLEANUP_ROLE_ARN: cleanupRole.roleArn, CLEANUP_DLQ_ARN: cleanupQueue.queueArn,
      },
    });
    new lambda.EventInvokeConfig(this, 'AsyncFailures', {
      function: api, retryAttempts: 2, maxEventAge: Duration.hours(6),
      onFailure: new destinations.SqsDestination(cleanupQueue),
    });
    new events.Rule(this, 'ScheduleCompletedFiles', {
      eventPattern: {
        source: ['aws.s3'], detailType: ['Object Created'],
        detail: { bucket: { name: [files.bucketName] }, object: { key: [{ prefix: 'files/' }] } },
      },
      targets: [new eventTargets.LambdaFunction(api, {
        event: events.RuleTargetInput.fromObject({
          source: 'fileshare.created', key: events.EventField.fromPath('$.detail.object.key'),
          completedAt: events.EventField.fromPath('$.time'),
        }),
        deadLetterQueue: cleanupQueue, maxEventAge: Duration.hours(24), retryAttempts: 185,
      })],
    });
    const functionUrl = api.addFunctionUrl({ authType: lambda.FunctionUrlAuthType.AWS_IAM });
    const headers = new cloudfront.ResponseHeadersPolicy(this, 'SecurityHeaders', {
      securityHeadersBehavior: {
        contentSecurityPolicy: { override: true, contentSecurityPolicy: `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self' https://${files.bucketDualStackDomainName}; img-src 'self' data:; base-uri 'none'; form-action 'self'; frame-ancestors 'none'` },
        contentTypeOptions: { override: true },
        frameOptions: { frameOption: cloudfront.HeadersFrameOption.DENY, override: true },
        referrerPolicy: { referrerPolicy: cloudfront.HeadersReferrerPolicy.NO_REFERRER, override: true },
        strictTransportSecurity: { accessControlMaxAge: Duration.days(365), includeSubdomains: false, override: true },
      },
      customHeadersBehavior: { customHeaders: [{ header: 'Permissions-Policy', value: 'camera=(), microphone=(), geolocation=()', override: true }] },
    });
    const apiOrigin = origins.FunctionUrlOrigin.withOriginAccessControl(functionUrl);
    const controlBehavior: cloudfront.BehaviorOptions = {
      origin: apiOrigin,
      allowedMethods: cloudfront.AllowedMethods.ALLOW_ALL,
      cachePolicy: cloudfront.CachePolicy.CACHING_DISABLED,
      originRequestPolicy: cloudfront.OriginRequestPolicy.ALL_VIEWER_EXCEPT_HOST_HEADER,
      viewerProtocolPolicy: cloudfront.ViewerProtocolPolicy.HTTPS_ONLY,
      responseHeadersPolicy: headers,
    };
    const distribution = new cloudfront.Distribution(this, 'Distribution', {
      domainNames: [domain], certificate: props.certificate, webAclId: props.webAclArn,
      defaultRootObject: 'index.html', minimumProtocolVersion: cloudfront.SecurityPolicyProtocol.TLS_V1_2_2021,
      httpVersion: cloudfront.HttpVersion.HTTP2_AND_3,
      enableIpv6: true,
      priceClass: cloudfront.PriceClass.PRICE_CLASS_100,
      defaultBehavior: {
        origin: origins.S3BucketOrigin.withOriginAccessControl(website),
        viewerProtocolPolicy: cloudfront.ViewerProtocolPolicy.REDIRECT_TO_HTTPS,
        cachePolicy: cloudfront.CachePolicy.CACHING_OPTIMIZED, responseHeadersPolicy: headers,
      },
      additionalBehaviors: { '/api/*': controlBehavior, '/d/*': { ...controlBehavior, allowedMethods: cloudfront.AllowedMethods.ALLOW_GET_HEAD } },
      errorResponses: [{ httpStatus: 403, ttl: Duration.seconds(0) }, { httpStatus: 404, ttl: Duration.seconds(0) }],
    });
    new deployment.BucketDeployment(this, 'DeployWebsite', {
      sources: [deployment.Source.asset('web/dist')], destinationBucket: website,
      distribution, distributionPaths: ['/*'],
      cacheControl: [deployment.CacheControl.maxAge(Duration.minutes(5))],
      prune: true, retainOnDelete: true,
    });
    new route53.ARecord(this, 'Alias', { zone, recordName: 'send', target: route53.RecordTarget.fromAlias(new targets.CloudFrontTarget(distribution)) });
    new route53.AaaaRecord(this, 'AliasIPv6', { zone, recordName: 'send', target: route53.RecordTarget.fromAlias(new targets.CloudFrontTarget(distribution)) });

    const errors = new cloudwatch.Alarm(this, 'ApiErrors', {
      metric: api.metricErrors({ period: Duration.minutes(5) }), threshold: 1, evaluationPeriods: 1,
      treatMissingData: cloudwatch.TreatMissingData.NOT_BREACHING,
    });
    const throttles = new cloudwatch.Alarm(this, 'ApiThrottles', {
      metric: api.metricThrottles({ period: Duration.minutes(5) }), threshold: 1, evaluationPeriods: 1,
      treatMissingData: cloudwatch.TreatMissingData.NOT_BREACHING,
    });
    const cleanupFailures = new cloudwatch.Alarm(this, 'CleanupFailureAlarm', {
      metric: cleanupQueue.metricApproximateNumberOfMessagesVisible({ period: Duration.minutes(5) }),
      threshold: 1, evaluationPeriods: 1, treatMissingData: cloudwatch.TreatMissingData.NOT_BREACHING,
    });
    if (props.alertEmail) {
      const key = new kms.Key(this, 'AlertKey', { enableKeyRotation: true, removalPolicy: RemovalPolicy.RETAIN });
      key.addToResourcePolicy(new iam.PolicyStatement({
        principals: [new iam.ServicePrincipal('cloudwatch.amazonaws.com')],
        actions: ['kms:Decrypt', 'kms:GenerateDataKey*'], resources: ['*'],
        conditions: { StringEquals: { 'aws:SourceAccount': this.account }, ArnLike: { 'aws:SourceArn': this.formatArn({ service: 'cloudwatch', resource: 'alarm', resourceName: '*', arnFormat: ArnFormat.COLON_RESOURCE_NAME }) } },
      }));
      const topic = new sns.Topic(this, 'Alerts', { masterKey: key });
      topic.addSubscription(new subscriptions.EmailSubscription(props.alertEmail));
      errors.addAlarmAction(new actions.SnsAction(topic));
      throttles.addAlarmAction(new actions.SnsAction(topic));
      cleanupFailures.addAlarmAction(new actions.SnsAction(topic));
      new budgets.CfnBudget(this, 'MonthlyBudget', {
        budget: { budgetName: 'FileshareMonthly', budgetType: 'COST', timeUnit: 'MONTHLY',
          budgetLimit: { amount: 20, unit: 'USD' }, costFilters: { TagKeyValue: ['user:Application$fileshare'] },
        },
        notificationsWithSubscribers: [{ notification: { notificationType: 'ACTUAL', comparisonOperator: 'GREATER_THAN', threshold: 80 },
          subscribers: [{ address: props.alertEmail, subscriptionType: 'EMAIL' }],
        }],
      });
    }
    if (props.auditLogs) {
      const trail = new cloudtrail.Trail(this, 'FileAudit', { bucket: accessLogs, s3KeyPrefix: 'audit', isMultiRegionTrail: false, includeGlobalServiceEvents: false });
      trail.addS3EventSelector([{ bucket: files }], { readWriteType: cloudtrail.ReadWriteType.ALL, includeManagementEvents: true });
    }
    new CfnOutput(this, 'WebsiteUrl', { value: `https://${domain}` });
    new CfnOutput(this, 'DataBucket', { value: files.bucketName });
    new CfnOutput(this, 'ApiFunctionName', { value: api.functionName });
    new CfnOutput(this, 'DistributionId', { value: distribution.distributionId });
    new CfnOutput(this, 'LogGroup', { value: logGroup.logGroupName });
    new CfnOutput(this, 'CleanupFailureQueue', { value: cleanupQueue.queueUrl });
  }
}
