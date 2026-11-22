import { CfnOutput, CfnParameter, Stack, type StackProps } from 'aws-cdk-lib';
import * as acm from 'aws-cdk-lib/aws-certificatemanager';
import * as route53 from 'aws-cdk-lib/aws-route53';
import * as waf from 'aws-cdk-lib/aws-wafv2';
import type { Construct } from 'constructs';

export class EdgeStack extends Stack {
  readonly certificate: acm.Certificate;
  readonly webAcl: waf.CfnWebACL;

  constructor(scope: Construct, id: string, props: StackProps) {
    super(scope, id, props);
    const hostedZoneId = new CfnParameter(this, 'HostedZoneId', {
      type: 'String', description: 'Existing public Route 53 hosted zone ID for schwabauer.co.',
      allowedPattern: 'Z[A-Z0-9]+',
    });
    const zone = route53.HostedZone.fromHostedZoneAttributes(this, 'Zone', {
      hostedZoneId: hostedZoneId.valueAsString, zoneName: 'schwabauer.co',
    });
    this.certificate = new acm.Certificate(this, 'Certificate', {
      domainName: 'send.schwabauer.co', validation: acm.CertificateValidation.fromDns(zone),
    });
    this.webAcl = new waf.CfnWebACL(this, 'RateLimits', {
      scope: 'CLOUDFRONT', defaultAction: { allow: {} },
      visibilityConfig: { cloudWatchMetricsEnabled: true, sampledRequestsEnabled: false, metricName: 'FileshareRequests' },
      rules: [
        { name: 'ControlRate', priority: 0, action: { block: {} },
          statement: { rateBasedStatement: { limit: 10000, aggregateKeyType: 'IP',
            scopeDownStatement: { byteMatchStatement: {
              searchString: '/api/', fieldToMatch: { uriPath: {} }, positionalConstraint: 'STARTS_WITH',
              textTransformations: [{ priority: 0, type: 'NONE' }],
            } },
          } },
          visibilityConfig: { cloudWatchMetricsEnabled: true, sampledRequestsEnabled: false, metricName: 'FileshareControlRate' },
        },
        { name: 'ShareRate', priority: 1, action: { block: {} },
          statement: { rateBasedStatement: { limit: 300, aggregateKeyType: 'IP',
            scopeDownStatement: { byteMatchStatement: {
              searchString: '/d/', fieldToMatch: { uriPath: {} }, positionalConstraint: 'STARTS_WITH',
              textTransformations: [{ priority: 0, type: 'NONE' }],
            } },
          } },
          visibilityConfig: { cloudWatchMetricsEnabled: true, sampledRequestsEnabled: false, metricName: 'FileshareShareRate' },
        },
      ],
    });
    new CfnOutput(this, 'CertificateArn', { value: this.certificate.certificateArn });
  }
}
