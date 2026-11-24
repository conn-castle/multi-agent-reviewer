# On-demand UI screenshots

Run the layout review from the repository root:

```sh
npm run screenshots --prefix browser-tests
```

The default run captures representative page layouts, dialogs, empty and populated data, and recovery flows at all three sizes. It uses the documentation index and install guide to represent the shared guide layout. The [layout review selection](layout-review.mjs) lists the chosen checkpoints.

The Back up checkpoint starts both backup jobs while image preparation is still in progress. It shows zero completed backups and paused reviews. Signed-in Home is captured with the navigation menu closed. The full matrix includes the open-menu state and the later Back up checkpoint.

Use the repository's existing Node, Go, Python 3, website dependencies, and Playwright Chromium setup. The ordinary browser test command and CI do not run the screenshot suite. The run launches only loopback servers and exercises the checked-out UI with synthetic account, review, and installation data. The browser blocks requests to external origins.

Open the printed `index.html` path. The search box matches an ID, route, title, or viewport. Each stable ID has a surface, scenario, state, and viewport, for example `updates/lifecycle/check/mobile`. The image path is `images/<id>.png`. The index links to every PNG and to `manifest.json`, which records the Git revision, working-tree status, routes, viewport sizes, and any failed captures. If a run fails partway through, it exits nonzero and preserves the images it did capture.

Use the full state matrix for a broader capture or an exact lookup. An ID prefix can select a surface, scenario, or state. A complete ID captures one image.

```sh
npm run screenshots --prefix browser-tests -- --all-states
npm run screenshots --prefix browser-tests -- --only updates/lifecycle
npm run screenshots --prefix browser-tests -- --only updates/lifecycle/check/mobile
```

| Viewport | CSS pixels |
| --- | --- |
| Desktop | 1440 × 1000 |
| Tablet | 834 × 1112 |
| Mobile | 390 × 844 |

Each run gets its own `mar-screenshots-*` directory under the operating system's temporary directory. The runner closes the browser and fixture servers and leaves the directory available for review. Regular pages are captured in full. Dialogs and responsive navigation overlays use the viewport to show where content is initially clipped or scrollable.

The full matrix discovers public Next.js pages and the HTML views emitted by the AWS test fixtures. Named scenarios exercise layout-dependent states for account and licensing, installation and recovery, GitHub setup, AWS progress and download renewal, the dashboard and first-run walkthrough, and the update lifecycle. Layout inputs include installation use, AWS sign-in method, review status, trial status, all 16 repository inheritance combinations, and empty or populated data. Extend the corresponding scenario when adding a distinct UI state. The suite samples free-form text and list lengths using representative data. Hosted Clerk widgets, AWS and GitHub console pages, provider authorization pages, browser-native prompts, and live customer data are outside the local capture.
