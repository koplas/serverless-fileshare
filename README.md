# send.schwabauer.co

Minimal serverless file sharing: plain HTML/CSS and TypeScript, a compiled Go ARM64 Lambda, direct S3 multipart uploads, and AWS CDK in TypeScript. No JavaScript framework, browser AWS SDK, database, VPC, NAT gateway, or always-on server.

## Use

1. Open https://send.schwabauer.co and enter the shared upload password.
2. Select a file up to **100 GiB**. Files are sent directly to S3 in 32 MiB chunks, with up to four requests active.
3. Copy the finished link. Anyone holding it can download without signing in.
4. To resume after closing the browser, reopen the site in the same browser profile, enter the password, reselect the original file, and resume. Every already-uploaded chunk is verified against the selected file before reuse.

Pause retains server-side parts. Cancel aborts the incomplete upload; it does not delete an already-completed shared file. Clearing this site's IndexedDB loses local resume discovery and saved links. Uploading stops when the browser closes; it does not continue in the background. A current browser with HTTPS, IndexedDB, Web Crypto, and Web Locks is required.

The deployment password is saved in this Mac's login Keychain as service `send.schwabauer.co`, account `fileshare-upload`. Retrieve it locally, then save it in your password manager:

```sh
security find-generic-password -s send.schwabauer.co -a fileshare-upload -w
```

Only a SHA-256 hash is deployed and stored in the GitHub Actions secret. Passwords are kept in browser memory, not IndexedDB. Use a generated high-entropy password, not a human-chosen phrase: the backend hash is not a slow password KDF.

## Architecture

- CloudFront serves a private static S3 bucket and routes `/api/*` and `/d/*` to an IAM-authenticated Lambda Function URL using Origin Access Control.
- Go runs on `provided.al2023`, ARM64, from a stripped ZIP binary, with 256 MiB memory, no VPC, no layers, and no provisioned concurrency.
- The private data bucket holds `files/`, immutable `sessions/` records and abort markers, and immutable `completed/` timestamps. S3 is authoritative for uploaded parts; IndexedDB stores local receipts and history.
- The API requires `X-Upload-Password` for all management operations. CloudFront owns the origin `Authorization` header. JSON requests include the SHA-256 body hash required by Lambda URL OAC.
- Share links contain random 256-bit tokens. Lambda checks the final object and redirects to a fresh short-lived S3 download URL. It never proxies file bytes. Files download as attachments, not active content on the application origin.
- WAF rate rules protect control and share-resolution endpoints. Private buckets block public access, disable ACLs, enforce TLS, and use SSE-S3 encryption. IAM is scoped to the application buckets, schedule group, and roles.
- Storage and Lambda run in **eu-central-1**. The CloudFront certificate and WAF Web ACL live in **us-east-1**; Route 53 uses the existing `schwabauer.co` public zone. CDK manages the cross-region certificate/WAF references.
- CloudFront IPv6 is explicitly enabled with A and AAAA aliases. Upload and download URLs use S3 dual-stack endpoints, which advertise both IPv4 and IPv6 addresses; the browser CSP allows that exact dual-stack bucket host.

### Retention

Incomplete multipart uploads become eligible for abortion **30 days after initiation**, not after last activity. The API also rejects expired sessions. Resume does not extend that deadline. Session records expire after 30 days without being refreshed by progress writes.

Completed files are scheduled for deletion **90 days after completion** with one-shot EventBridge Scheduler jobs invoking the same Go Lambda. S3 object-created events also establish these schedules, closing the crash window if the browser disappears immediately after completion. Completion records anchor retries to a fixed timestamp. Schedules delete themselves after running.

This is deliberately not a 90-day lifecycle rule on the file: [S3 dates multipart objects from initiation](https://docs.aws.amazon.com/AmazonS3/latest/userguide/UsingMetadata.html), which would delete resumed uploads early. A 120-day-from-initiation lifecycle rule is a last-resort backstop, not the normal deletion mechanism. Completion records expire after 120 days. File-bucket versioning is disabled so deletion does not retain old versions. Scheduler runs and lifecycle processing are asynchronous; these are not exact-instant access cutoffs.

Delivery failures and failed asynchronous Lambda executions go to an encrypted SQS dead-letter queue retained for 14 days. Inspect the `CleanupFailureQueue` stack output and the cleanup failure alarm; a queued failure requires investigation and redrive. The Lambda must continue to exist for scheduled deletion; dismantling the app stops that mechanism even though retained buckets still have their lifecycle backstop.

## Development and checks

Prerequisites: Go 1.27 (the CI toolchain), Node.js 26.14.0 (pinned in `.node-version`), npm, and AWS CLI v2 for manual deployment.

```sh
npm ci
npm run check
npm test
npm run build
```

`npm run build` bundles the framework-free frontend to `web/dist/` and cross-compiles `build/lambda/bootstrap` for Linux ARM64. It needs no Docker. Generated assets, dependency directories, CDK output, and local environment files are ignored by Git.

For offline synthesis, no AWS credentials or hosted-zone lookups are needed:

```sh
CDK_DEFAULT_ACCOUNT=964973820666 CDK_DEFAULT_REGION=eu-central-1 npx cdk synth --strict --quiet
```

The backend also has an explicit local HTTP mode, using the **same real API implementation**:

```sh
# Export DATA_BUCKET, UPLOAD_PASSWORD_SHA256 and the CLEANUP_* configuration first.
# AWS SDK credentials use the standard CLI/SDK credential chain.
npm run build:web
(cd backend && LISTEN_ADDR=127.0.0.1:8080 STATIC_DIR=../web/dist go run ./cmd/fileshare)
```

For local integration tests, an S3/Scheduler-compatible emulator may be selected with `AWS_ENDPOINT_URL=http://127.0.0.1:5051`, test AWS credentials, and `S3_FORCE_PATH_STYLE=true`. Create the bucket and scheduler group and configure the bucket's PUT CORS for `http://127.0.0.1:8080`, exposing `ETag` and `x-amz-checksum-sha256`. Emulation is explicitly configured; production never silently falls back to local storage or mock responses.

The emulator must implement SHA-256 part checksums in `ListParts`. Emulators that omit them (including the Moto version used during initial verification) cannot exercise safe resume; the app deliberately rejects missing checksums. Verify those flows against real S3 instead of weakening integrity checks.

## Infrastructure deployment

Three CDK stacks:

- `FileshareGitHubAccess` — the GitHub main-branch OIDC deployment role, reusing the account's existing GitHub OIDC provider.
- `FileshareEdge` — certificate and WAF in `us-east-1`.
- `Fileshare` — Frankfurt resources, CloudFront distribution, static asset deployment and DNS. Termination protection and retained buckets protect against accidental stack deletion.

The AWS account is `964973820666`; the existing public hosted zone is `Z07721721RONS71L2EZMD`. CDKToolkit is bootstrapped in both regions. Initial operator setup:

```sh
npm ci
npm run build
npm run password  # Save the generated password; deploy only the printed hash.
npx cdk diff --no-change-set
npx cdk deploy FileshareGitHubAccess --require-approval broadening
npx cdk deploy FileshareEdge Fileshare --require-approval broadening \
  --parameters '*:HostedZoneId=Z07721721RONS71L2EZMD' \
  --parameters 'Fileshare:UploadPasswordSha256=<generated-hash>'
```

On another account, create or import a GitHub Actions OIDC provider with audience `sts.amazonaws.com`, update the account/zone configuration, and bootstrap both regions first. Do not replace the existing provider managed elsewhere.

### GitHub Actions

Repository: https://github.com/koplas/serverless-fileshare

Pull requests run TypeScript checks, Go race-enabled tests, production builds and offline CDK synthesis. Pushes to `main` and manual runs on `main` run those checks and then deploy `FileshareEdge` and `Fileshare`. The workflow does not automatically modify the deployment trust stack. Actions are pinned to verified commit SHAs. Deployments are serialized per branch; running deployments are not canceled halfway through.

Configured repository variables:

- `AWS_ACCOUNT_ID`: `964973820666`
- `HOSTED_ZONE_ID`: `Z07721721RONS71L2EZMD`
- `AWS_DEPLOY_ROLE_ARN`: `arn:aws:iam::964973820666:role/FileshareGitHubDeploy`

Configured repository secret:

- `UPLOAD_PASSWORD_SHA256`: hash of the generated shared password.

There are **no long-lived AWS access keys in GitHub**. OIDC trusts only the immutable subject `repo:koplas@54645365/serverless-fileshare@1467477508:ref:refs/heads/main` with the STS audience. The owner/repository IDs match this repository's OIDC configuration; repository-name reuse cannot inherit deployment access. Pull requests cannot assume the role. The role can assume only the two regions' CDK bootstrap deployment, file-publishing and lookup roles. Standard CDK bootstrap CloudFormation execution roles have AdministratorAccess: treat write access to `main` and workflow files as privileged AWS infrastructure access. Apply branch protection before inviting untrusted contributors.

To rotate the password, generate a new one, update the GitHub secret with its hash, redeploy, and update the Keychain/password-manager entry. Existing download links are independent of the upload password. Rotation invalidates management requests using the old password.

## Operations and costs

Use the `WebsiteUrl`, `DataBucket`, `ApiFunctionName`, `DistributionId`, `LogGroup`, and `CleanupFailureQueue` stack outputs. Lambda logs have 30-day retention; private encrypted S3 access logs also expire after 30 days. Access logs can contain bearer capabilities: restrict access and do not share raw logs or signed URLs. CloudWatch alarms cover Lambda failures/throttles and the cleanup DLQ.

Optional `-c alertEmail=you@example.com` adds email alarm notifications and a USD 20/month tag-filtered budget alert at 80%. Confirm the SNS email subscription and activate the `Application` cost-allocation tag in Billing for the budget filter to work. Pass the same context on subsequent deployments, including the workflow, to preserve these optional resources. Optional `-c auditLogs=true` adds paid S3 CloudTrail data-event auditing.

Storage, internet downloads, retained partial uploads, S3 requests, WAF, logs/alarms and cleanup scheduling contribute to cost. [S3 pricing](https://aws.amazon.com/s3/pricing/). WAF protects API requests, not already-issued S3 download URLs; a leaked share link can generate bandwidth charges. Rate limits and budget alerts are not hard spending caps. This app has no malware scanning, end-to-end encryption, individual user accounts, or download quotas; upload access is intended only for a small trusted group.

## Verification performed

- TypeScript checks, Go race tests, Linux ARM64 build and strict CDK synthesis.
- Live 256 MiB browser upload paused at 64 MiB, full browser process restart, file reselection, checksum-verified resume, and download matching the original SHA-256.
- Real S3 multipart reconciliation, missing-part rejection, completion retry, zero-byte files, cancellation and public share redirects.
- IPv6-only website/API access, signed S3 upload and signed S3 download.
- Stored schedule timestamp checked against completion + 90 days; its real Lambda cleanup payload invoked successfully against a test object.

The workstation's recursive DNS resolver temporarily cached the pre-deployment missing record. Authoritative/public DNS and direct IPv4/IPv6 HTTPS were verified; browser verification used the public DNS address while preserving the real hostname and TLS validation.
