// The manual review set includes distinct layouts and representative inputs.
// Use the full matrix when a particular data or workflow state needs review.
const reviewed = {
  'website/marketing/coming-soon': ['default'],
  'website/marketing/signed-in': ['default'],
  'website/marketing/not-found': ['default'],
  'website/auth-unavailable/sign-in': ['default'],

  'website/account/home-empty': ['default'],
  'website/account/home-commercial': ['default'],
  'website/account/installations-multiple': ['default'],
  'website/account/licensed-accounts-commercial': ['default'],
  'website/account/billing-commercial': ['default'],
  'website/account/settings-commercial': ['default'],
  'website/account/account-dialogs': ['account-found'],
  'website/account/installation-details-needs-attention': ['default'],

  'website/installation/signed-out-no-purpose': ['default'],
  'website/installation/create-noncommercial-sso': ['form', 'approval-instructions', 'preparing-aws-tab'],
  'website/installation/progress-completing': ['default'],
  'website/installation/progress-review-infrastructure-failed': ['default'],
  'website/installation/cleanup-aws-reported': ['default'],
  'website/connection/choose-use-pending': ['noncommercial-unconfirmed'],
  'website/download-renewal/pending': ['default'],

  'onboarding/welcome': ['default'],
  'onboarding/found': ['default'],
  'onboarding/ready': ['default'],
  'onboarding/github-ready': ['default'],
  'onboarding/repositories-not-approved': ['default'],
  'onboarding/final-complete': ['default'],
  'basic/bootstrap-finish': ['default'],
  'basic/workspace-ready': ['default'],
  'basic/settings-installation': ['default'],
  'basic/license-connect': ['default'],
  'basic/connection-response': ['default'],
  'progress/running': ['default'],
  'progress/download-expired': ['default'],
  'progress/renewal-pending': ['default'],

  'dashboard/sign-in': ['default'],
  'dashboard/reviews-populated': ['all'],
  'dashboard/reviews-empty': ['default'],
  'dashboard/history-unavailable': ['default'],
  'dashboard/review-detail-complete': ['overview', 'findings'],
  'dashboard/pull-request-picker': ['selected', 'queued'],
  'dashboard/connections': ['default'],
  'dashboard/connection-device-code': ['default'],
  'dashboard/connection-failed': ['default'],
  'dashboard/review-settings': ['default'],
  'dashboard/repositories': ['default'],
  'dashboard/repository-settings': ['override-reviewers'],
  'dashboard/installation': ['default'],

  'walkthrough/first-run': ['arrival', 'providers-unconnected', 'review-settings', 'repositories', 'ready'],
  'updates/lifecycle': ['available', 'back-up-in-progress', 'check', 'complete'],
  'updates/recovery': ['status-unreadable', 'checks-failed'],
};

// A static fixture that failed to start contributes no cases. The run records
// that failure, so only its own layouts are left out.
export function layoutReview(cases, unavailable = new Set()) {
  const layouts = new Map(Object.entries(reviewed));
  const available = new Set(cases.map(({ id }) => id));
  // The documentation index and install guide represent the shared guide layout.
  for (const id of available) {
    if (id.startsWith('website/page/docs/') && id !== 'website/page/docs/install') continue;
    if (id.startsWith('website/page/')) layouts.set(id, ['default']);
  }
  // When the docs guide exists, the old help URL redirects to it.
  if (!available.has('website/page/docs/install')) {
    layouts.set('website/documentation/install-help', ['default']);
  }
  for (const id of layouts.keys()) {
    if (available.has(id)) continue;
    if (unavailable.has(id.split('/')[0])) layouts.delete(id);
    else throw new Error('Layout review scenario is missing: ' + id);
  }
  return layouts;
}
