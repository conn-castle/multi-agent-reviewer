# Annotating live hosted content

Use this mode when the user wants to annotate the actual working application,
including its saved settings, authenticated pages, and normal interactions.
The local CLI accepts files and loopback apps; it cannot attach to an arbitrary
remote URL. Do not replace the requested live application with simulated data
or disguise a remote proxy as a loopback app.

## Integrate on the existing origin

Use an authorized development deployment or an existing application integration
point. Preserve its origin, authentication, authorization, API behavior and
security policy. The user signs in normally in their own browser. Do not inject
sessions, copy credentials, weaken CSP, or change OAuth callbacks to make the
overlay work.

Read [the embedding contract](../EMBEDDING.md). Bundle `review_geometry.js` then
`review_overlay.js` in one private scope, followed by the host adapters. Pin the
engine snapshot to its upstream commit, retain attribution and its license,
and do not edit the copied targeting engine independently.

Enable the overlay only for the intended review, such as an explicit query
parameter on an authenticated application page. Keep ordinary application
visits unchanged. The query switch activates UI; it is not authentication.
Mount one engine per document and reuse it through SPA navigation. If sign-in
returns without the query parameter, tell the user to reopen the review link
after signing in.

Before mounting, confirm that the page URL, frame URLs and annotatable content
contain no credentials. Do not annotate sign-in, OAuth callback or setup handoff
pages carrying authorization/device codes, tokens, session values or signed
links in their query or fragment. Complete the handoff and navigate to the
canonical application URL first. An ordinary review switch or application route
is fine; if a required URL value cannot be confirmed non-sensitive, stop and
report the blocker. Apply this check on SPA navigation too: suspend before
entering a sensitive route, and resume only on a clean application URL.

The engine captures the page's query and fragment verbatim and can capture
visible text and element attributes. Excluding separate session/CSRF fields
does not remove secrets embedded in these records. Prevent their collection
before draft persistence; do not silently redact exported `page_url` fields
afterward, which would break their target identity. Inspect the envelope for
unexpected sensitive content before inviting the user to share it.

## Browser-local drafts

Use host adapters to save idempotent comment patches in browser storage. Scope
the storage key to the review and current authenticated user. Merge comments
by ID and apply `deleted_ids`; preserve the complete records, including
`page_url`, `page_title`, element or text targets, anchors, and frame/shadow
paths. Never store application sessions, CSRF tokens, credentials or a full
workspace snapshot with the comments.

Start a new review empty. Reuse that review's draft across its own reloads and
navigation; do not preload a prior submitted review. Keep completed reviews
distinct from drafts, and retain drafts on export or storage failures. Report
storage errors instead of silently assuming comments were saved. Browser-local
storage is not a server backup and can be cleared by the browser.

## Copy by default, download by choice

Make **Copy comments** the primary completion action. Export the full JSON
envelope below using `navigator.clipboard.writeText` in the reviewer's secure
browser context. Keep completion local and show a visible confirmation only
after the clipboard promise resolves. Ask the user to paste the copied JSON
into the conversation; copying is not delivery to the agent.

Offer **Download comments** as an explicit secondary action using the same
payload. It can download a snapshot while leaving the review editable. Explain
that the user should attach the resulting JSON file. If clipboard access is
unavailable or rejected, show an actionable error, retain the comments, and
leave Download available. Do not silently download instead or claim copying
succeeded. Use the embedding hooks rather than modifying the engine.

The payload format is:

```js
function payload(api) {
  return {
    version: 2,
    source: { type: "url", value: location.origin + "/" },
    submitted_at: new Date().toISOString(),
    comments: api.getComments(),
  };
}
```

For a host with synchronous browser-local draft persistence, the completion
adapters can follow this shape. `archive`, `clearDraft`, `cancel`, `downloadJson`
and `notify` belong to the host: archive the full payload, download a JSON Blob with an
explicit filename, and display an accessible status message without navigating
away. After archiving succeeds, `clearDraft` synchronously removes this review's
stored draft and resets the host's `currentReviewDraft` to an empty array.
Only then clear the engine's comments. Let persistence errors reach the engine
so it can keep the review available; downloading a snapshot does not clear it.

`notify` runs after those clears. The engine treats any rejection from
`onFinish` as a failed completion and unlocks the UI, but it does not restore
comments already passed to `clearComments()` or a draft already removed. Every
host adapter must therefore make post-clear notification non-throwing and
non-rejecting. Catch its failure locally. A status-message failure is not a
reason to retry: the copy and archive already succeeded, and a retry would
reopen an empty review. Notification used by a download action may still
throw, because that action does not clear the review.

```js
createHtmlReview({
  saveDraft,
  flushOnPageHide: saveDraft,
  initialComments: currentReviewDraft,
  submitLabel: "Copy comments",
  actions: [{
    label: "Download comments",
    run(api) {
      downloadJson(payload(api), "review-comments.json");
      notify("Comments downloaded. Attach the file in the conversation.");
    },
  }],
  async onFinish(action, api) {
    if (action === "cancel") return cancel();
    if (!window.isSecureContext || !navigator.clipboard?.writeText)
      throw new Error("Clipboard unavailable. Choose Download comments.");
    const result = payload(api);
    try {
      await navigator.clipboard.writeText(JSON.stringify(result, null, 2));
    } catch {
      throw new Error("Copy was blocked. Allow clipboard access or choose Download comments.");
    }
    archive(result);
    clearDraft();
    api.clearComments();
    try {
      await Promise.resolve(
        notify("Comments copied. Paste them into the conversation."),
      );
    } catch {
      // The copy and archive already succeeded. Rethrowing would reopen an
      // empty review because the engine cannot restore cleared comments.
    }
  },
});
```

Clipboard permissions and user activation vary by browser. Keep the copy path
free of network requests before the clipboard call and verify the actual click
flow. A failed copy must not mark the review complete. With asynchronous remote
persistence, account for the engine's flush before completion rather than
assuming clipboard activation survives it.

## Temporary deployment and verification

Keep the instrumentation separate from the product change under review. For a
bundled application, append the opt-in engine and adapters during an isolated
build rather than changing generated product source. Reuse existing builders
and caches. A named Docker build context can supply the instrumented asset
without adding it to the normal source tree.

Record the exact target environment, original artifact/version, temporary
artifact/version, and a restoration command before replacing a deployed asset
or function. Verify the destination and use its conditional version/revision
check when available. A direct temporary runtime update may differ from its
declared infrastructure version; record that drift and do not report it as a
normal qualified release. Restore the original only if the temporary version
is still installed, so restoration cannot overwrite a newer deployment.
Deployment and repository permissions still come from the user's task; this
guide does not grant them.

Verify that ordinary visits have no toolbar, the review link mounts once,
application interactions remain usable, and real saves still use the real
backend. Exercise comment creation, route changes, reload, clipboard success,
clipboard rejection with comments retained, and explicit download. Confirm
exported records retain page and target metadata. Check deployed asset identity,
security headers and anonymous access restrictions after deployment. Do not
claim authenticated behavior from anonymous probes or synthetic browser tests;
the user must confirm their own sign-in and working live page.

Tell the user this is the live application and that saved changes are real.
Provide the opt-in link, explain Copy and Download, and end the turn for their
review. Do not inspect their drafts or poll for browser-local feedback.

When the user pastes JSON or attaches a download, read it once and return every
comment with its page, target and frame data intact before addressing it. If
they only say "Sent", explain that clipboard content must be pasted or the
download attached; it has not been sent to the agent automatically. After the
review is received, retire temporary instrumentation within the existing
authorization, preserving comments and other active services.
