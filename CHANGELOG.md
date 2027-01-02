# Changelog

All notable changes to Multi-Agent Reviewer are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- Repository governance baseline (`LICENSE`, `SECURITY.md`, `CHANGELOG.md`, and GitHub issue/PR templates).
- Commercial v1 launch-readiness work in progress.
- `migrate-lambdas-to-zip`, a release-worker command that moves an installation from container-image to ZIP Lambda functions ([runbook](docs/zip-lambda-migration.md)).

### Changed
- All Lambda functions run from ZIP packages on `provided.al2023` instead of container images, so AWS no longer rejects their first request after weeks without use. A release now has six container images and four Lambda packages. **Existing installations need the one-time operator migration, which changes the dashboard, webhook and update page addresses.**
- Pull request preparation always runs on Fargate.
- New browser installations use the newest release in the update catalog, so they no longer stay on an older release after a promotion.
- The website reads the release catalog from a private S3 object on each request, so promoting or withdrawing a release no longer needs a website build, and each release carries its own installation starter. **The website needs a one-time [move to the S3 catalog](docs/ecr-public-distribution.md#moving-a-live-site-to-the-s3-catalog).**
- AWS Backup deletes the review history and settings backups taken before an update after 7 days instead of 30. Existing backups keep their 30-day lifetime, and so do the backups taken by an update from v0.1.0 or earlier, because the installed release takes them.
- Bundled Antigravity is 1.6.7, Grok is 1.0.122 and Agent Layer is 1.15.0.
- Browser updates refuse a plan that would replace a Lambda Function URL.
- Model choices refresh once an update reopens MAR. Previously the refresh ran while writes were still closed, so an ordinary update logged errors and raised the management alarm.
- Pull requests in repositories that use Git LFS can be reviewed. MAR still does not download LFS objects; the review and its Check list the changed LFS assets whose contents were unavailable.

## [0.1.0-alpha.55] - 2026-11-27

Pre-launch internal alpha baseline across `v0.1.0-alpha.1`–`v0.1.0-alpha.55`.

### Summary of Alpha Milestones
- **Pipeline & container isolation (`v0.1.0-alpha.1`–`v0.1.0-alpha.2`, 2026-09-07):** Initial private installer alpha, workflow-token package verification, and isolated container stages.
- **Browser installer, ECR Public & self-updates (`v0.1.0-alpha.3`–`v0.1.0-alpha.48`, 2026-10-31 to 2026-11-20):** Browser-based AWS installation and qualification, ECR Public image distribution, six-step self-update lifecycle with recovery, AWS Backup integration, and event-driven update orchestration.
- **Observability, backup & artifact baseline (`v0.1.0-alpha.49`–`v0.1.0-alpha.55`, 2026-11-23 to 2026-11-27):** Structured 30-day CloudWatch logging, per-step result and stop evidence files, ongoing review artifact backup, S3 Object Lock and 14-day snapshot expiry baseline, and `v0.1.0-alpha.55` release packaging.
