// Progressive enhancement: native same-origin forms and links still work
// without JS. Never send private setup URLs, form contents or cookies to
// diagnostics.
(() => {
  let busy = false;
  let submitting = false;
  // A submission takes priority over a status check: the check in flight is
  // cancelled, so it can't replace the form, and the submission runs next.
  let queued;
  let reading;
  let timer;
  let startedSavedApp = false;
  let shownGitHubAction;
  const waitingSince = Date.now();
  const statusPath = () => {
    const main = document.querySelector("main");
    const url = new URL(main?.dataset.pollUrl || "/setup", location.origin);
    if (url.origin !== location.origin) throw new Error("invalid_status_url");
    return url.pathname + url.search;
  };
  const notice = () => document.getElementById("action-feedback");
  // Finish setup's time-only estimate, from AWS's start of the running
  // execution. MAR's clock at the latest response advances by the larger of
  // this page's monotonic and wall-clock elapsed time, as on the website, so a
  // device clock offset cancels. It never reports AWS completion.
  let clock;
  let ticking;
  const sampleClock = (estimate) => {
    clock = {
      server: Number(estimate.dataset.serverTime),
      at: performance.now(),
      wall: Date.now(),
    };
  };
  function showEstimate() {
    const estimate = document.getElementById("finish-estimate");
    if (!estimate || !clock) {
      clearInterval(ticking);
      ticking = undefined;
      return;
    }
    ticking ??= setInterval(showEstimate, 1000);
    const measured = Number(estimate.dataset.measured);
    const budget = measured * 1.5;
    const now =
      clock.server +
      Math.max(0, performance.now() - clock.at, Date.now() - clock.wall);
    const elapsed = Math.max(0, (now - Number(estimate.dataset.started)) / 1000);
    const ratio = Math.min(
      0.98,
      elapsed <= measured * 0.75
        ? elapsed / measured
        : 0.75 +
            0.23 *
              Math.min(1, (elapsed - measured * 0.75) / (budget - measured * 0.75)),
    );
    const remaining = Math.max(0, Math.ceil(budget - elapsed));
    estimate.querySelector("[data-estimate-remaining]").textContent =
      remaining <= 0
        ? "Taking longer than estimated · Still checking AWS"
        : remaining > 60
          ? `About ${Math.ceil(remaining / 60)} min remaining`
          : `About ${Math.max(10, Math.ceil(remaining / 10) * 10)} sec remaining`;
    const bar = estimate.querySelector(".journey-bar");
    bar.setAttribute("aria-valuenow", String(Math.round(ratio * 100)));
    // Sized while hidden, so a new view doesn't animate from empty.
    bar.firstElementChild.style.width = `${ratio * 100}%`;
    bar.hidden = false;
  }
  function revealGitHubAction() {
    const control = document.querySelector("[data-github-action]");
    if (!control) {
      shownGitHubAction = undefined;
      return;
    }
    const action = control.dataset.githubAction;
    if (action === shownGitHubAction || document.visibilityState !== "visible") return;
    shownGitHubAction = action;
    const { top, bottom } = control.getBoundingClientRect();
    if (top < 0 || bottom > window.innerHeight) {
      control.scrollIntoView({ block: "center", behavior: "instant" });
    }
  }
  const schedule = () => {
    clearTimeout(timer);
    revealGitHubAction();
    // This form is offered only after GitHub returned App credentials. Keep
    // it actionable if the automatic submission fails or JavaScript is off.
    const savedApp = document.querySelector("form[data-continue-github]");
    if (savedApp && !startedSavedApp) {
      startedSavedApp = true;
      void update(savedApp.getAttribute("action"), savedApp);
      return;
    }
    if (document.querySelector("main")?.dataset.poll === "true")
      timer = setTimeout(() => update(statusPath(), undefined, true), 5000);
    const longWait = document.getElementById("long-wait");
    if (longWait?.hidden && Date.now() - waitingSince >= 60000) {
      longWait.hidden = false;
      // Announced once when it appears, without moving focus.
      const announcement = document.getElementById("status-announcement");
      if (announcement) announcement.textContent = longWait.textContent;
    }
  };
  // Owner selection changes only the status, feedback and confirmation card,
  // keeping the entered account, controls and their position in place.
  function updateOwner(current, next) {
    current
      .querySelector(".status")
      ?.replaceWith(next.querySelector(".status"));
    const form = current.querySelector('form[action="/setup/lookup"]');
    const nextForm = next.querySelector('form[action="/setup/lookup"]');
    form.querySelector("fieldset").disabled =
      nextForm.querySelector("fieldset").disabled;
    const feedback = nextForm.querySelector("#action-feedback");
    notice().className = feedback.className;
    notice().replaceChildren(...feedback.childNodes);
    const result = current.querySelector(".account-result");
    const nextResult = next.querySelector(".account-result");
    if (nextResult) {
      if (result) result.replaceWith(nextResult);
      else form.after(nextResult);
    } else result?.remove();
    current.dataset.state = next.dataset.state;
    current.dataset.poll = next.dataset.poll;
    const support = current.querySelector(".support-reference");
    const nextSupport = next.querySelector(".support-reference");
    if (nextSupport) {
      if (support) support.replaceWith(nextSupport);
      else current.querySelector("section").append(nextSupport);
    }
  }
  async function update(path, form, automatic = false, changeOwner = false) {
    if (busy) return;
    busy = true;
    submitting = Boolean(form);
    clearTimeout(timer);
    const button =
      form?.querySelector("button") ?? document.querySelector("[data-refresh]");
    const previous = button?.innerHTML;
    const lookupRequest = form?.getAttribute("action") === "/setup/lookup";
    if (!automatic) {
      if (notice()) notice().textContent = "";
      button?.setAttribute("aria-disabled", "true");
      if (button && form)
        button.textContent = lookupRequest
          ? "Looking up…"
          : form
            ? "Working…"
            : "Refreshing…";
    }
    const controller = new AbortController();
    const deadline = setTimeout(() => controller.abort(), 15000);
    if (!form) reading = controller;
    try {
      const response = await fetch(path, {
        method: form ? "POST" : "GET",
        credentials: "same-origin",
        cache: "no-store",
        headers: { "X-MAR-Status": "1" },
        ...(form ? { body: new URLSearchParams(new FormData(form)) } : {}),
        signal: controller.signal,
      });
      const onboarding =
        document.querySelector("main")?.dataset.onboarding === "true";
      // The GitHub bridge hands every outcome other than waiting or GitHub
      // to the installation status by a same-origin redirect.
      if (onboarding && response.redirected) {
        const target = new URL(response.url);
        if (target.origin !== location.origin || target.pathname !== "/setup")
          throw new Error("invalid_response");
        location.replace("/setup");
        return;
      }
      // A server or gateway failure (for example a transient 503) on an
      // automatic check, or on any GitHub bridge check, keeps the current
      // view and focus; polling continues until a check succeeds. A
      // definitive answer (such as 409 or 410) replaces the view.
      if (!response.ok && response.status >= 500 && (onboarding || automatic))
        throw new Error("status_unavailable");
      if (!response.headers.get("content-type")?.includes("text/html"))
        throw new Error("invalid_response");
      const doc = new DOMParser().parseFromString(
        await response.text(),
        "text/html",
      );
      const next = doc.querySelector("main");
      const current = document.querySelector("main");
      // Only an installation page can replace this one; anything else (a
      // gateway error or another page) is an unconfirmed refresh.
      if (!next?.hasAttribute("data-state") || !current)
        throw new Error("invalid_response");
      if (onboarding && next.dataset.onboarding !== "true")
        throw new Error("invalid_response");
      const nextEstimate = next.querySelector("#finish-estimate");
      const heading = () =>
        document.getElementById("setup-status-title")?.textContent.trim();
      const before = heading();
      const ownerForm = current.querySelector('form[action="/setup/lookup"]');
      if (
        (lookupRequest || changeOwner) &&
        ownerForm &&
        next.querySelector('form[action="/setup/lookup"]') &&
        !next.querySelector(".setup-status") &&
        !current.querySelector(".setup-status")
      ) {
        updateOwner(current, next);
        if (changeOwner) ownerForm.querySelector("#kind").focus();
        // The used control is now disabled; keep keyboard users on the
        // confirmation instead of the page body.
        else if (!current.contains(document.activeElement))
          current
            .querySelector(".account-result button")
            ?.focus({ preventScroll: true });
      } else if (
        form ||
        changeOwner ||
        next.dataset.state !== current.dataset.state ||
        next.querySelector(".status")?.innerHTML !== current.querySelector(".status")?.innerHTML ||
        next.querySelector(".setup-status")?.innerHTML !== current.querySelector(".setup-status")?.innerHTML ||
        // A new execution restarts the estimate; its countdown alone never
        // replaces the view.
        nextEstimate?.dataset.started !==
          current.querySelector("#finish-estimate")?.dataset.started ||
        (!response.ok && !automatic)
      ) {
        // Keep keyboard focus on the same control when it still exists,
        // found by id or, without one, as the only element with the same
        // tag, text and link. Focus the new step's heading when the replaced
        // view held focus, or when a requested check shows a new step
        // (Safari doesn't focus a clicked link). Otherwise automatic changes
        // are announced and never take focus.
        const focused = document.activeElement;
        const held = current.contains(focused);
        const nextHeading = next
          .querySelector("#setup-status-title")
          ?.textContent.trim();
        const same = held
          ? [...next.querySelectorAll(focused.tagName)].filter(
              (element) =>
                element.textContent === focused.textContent &&
                element.getAttribute("href") === focused.getAttribute("href"),
            )
          : [];
        current.replaceWith(next);
        const control =
          (focused?.id && document.getElementById(focused.id)) ||
          (!focused?.id && same.length === 1 ? same[0] : undefined);
        // The page made a heading or notice focusable; its server copy isn't.
        if (
          control &&
          focused.hasAttribute("tabindex") &&
          !control.hasAttribute("tabindex")
        )
          control.setAttribute("tabindex", focused.getAttribute("tabindex"));
        const target =
          form || (!response.ok && !automatic)
            ? (next.querySelector("#setup-status-title") ??
              next.querySelector("#action-feedback"))
            : !control && (held || (!automatic && nextHeading !== before))
              ? next.querySelector("#setup-status-title")
              : undefined;
        if (target) {
          target.setAttribute("tabindex", "-1");
          target.focus({ preventScroll: true });
        } else if (control && control !== document.activeElement)
          control.focus({ preventScroll: true });
      }
      // Continue from this response's clock before the next paint.
      if (nextEstimate) sampleClock(nextEstimate);
      showEstimate();
      if (form) history.replaceState(null, "", statusPath());
      document.title = doc.title;
      // The announcer sits outside <main>, so it survives replacement; it
      // speaks step changes only, never routine checks.
      const after = heading();
      const announcement = document.getElementById("status-announcement");
      // A focused heading is already spoken; announce other step changes.
      if (
        announcement &&
        after &&
        after !== before &&
        !form &&
        document.activeElement?.id !== "setup-status-title" &&
        (response.ok || automatic)
      )
        announcement.textContent = after;
      const checked = document.getElementById("last-checked");
      if (checked) {
        checked.classList.remove("check-error");
        checked.setAttribute("aria-live", automatic ? "off" : "polite");
        checked.textContent = `Checked ${new Date().toISOString().slice(11, 19) + " UTC"}${next.dataset.poll === "true" ? " · Updates automatically" : ""}`;
      }
    } catch {
      // A check cancelled for a submission reports nothing.
      if (controller.signal.reason === "submission") return;
      if (form) {
        const feedback = notice() ?? document.getElementById("last-checked");
        feedback.classList.add("error");
        feedback.setAttribute("aria-live", "polite");
        feedback.textContent = lookupRequest
          ? "Could not look up the account. Try again."
          : "Response unconfirmed. Reload to check saved setup before retrying.";
      } else {
        const checked = document.getElementById("last-checked");
        checked?.classList.add("check-error");
        checked?.setAttribute("aria-live", "polite");
        const message = "Could not refresh. Try again to confirm AWS status.";
        if (checked && checked.textContent !== message)
          checked.textContent = message;
      }
    } finally {
      clearTimeout(deadline);
      reading = undefined;
      busy = false;
      submitting = false;
      if (button?.isConnected) {
        button.removeAttribute("aria-disabled");
        button.innerHTML = previous;
      }
      const next = queued;
      queued = undefined;
      // A replaced page no longer holds the form; it shows the new state.
      if (next?.isConnected) void update(next.getAttribute("action"), next);
      else schedule();
    }
  }
  document.addEventListener("submit", (event) => {
    const form = event.target;
    if (!form.matches("form[data-pending]")) return;
    event.preventDefault();
    // One submission at a time: never a duplicate POST.
    if (submitting) return;
    if (busy) {
      // The latest submission is the user's choice; an earlier queued one
      // is released.
      if (queued !== form)
        queued?.querySelector("button")?.removeAttribute("aria-disabled");
      queued = form;
      form.querySelector("button")?.setAttribute("aria-disabled", "true");
      reading?.abort("submission");
      return;
    }
    void update(form.getAttribute("action"), form);
  });
  document.addEventListener("click", (event) => {
    const change = event.target.closest("[data-change-owner]");
    // While a check is in flight, these links load the page natively.
    if (change) {
      if (busy) return;
      event.preventDefault();
      void update("/setup", undefined, false, true);
      return;
    }
    const refresh = event.target.closest("[data-refresh]");
    if (!refresh || busy) return;
    event.preventDefault();
    void update(statusPath());
  });
  document.addEventListener("visibilitychange", () => {
    revealGitHubAction();
    if (
      document.visibilityState === "visible" &&
      document.querySelector("main")?.dataset.poll === "true"
    )
      void update(statusPath(), undefined, true);
  });
  const estimate = document.getElementById("finish-estimate");
  if (estimate) sampleClock(estimate);
  showEstimate();
  schedule();
})();
