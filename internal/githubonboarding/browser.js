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
  const waitingSince = Date.now();
  const statusPath = () => {
    const main = document.querySelector("main");
    const url = new URL(main?.dataset.pollUrl || "/setup", location.origin);
    if (url.origin !== location.origin) throw new Error("invalid_status_url");
    return url.pathname + url.search;
  };
  const notice = () => document.getElementById("action-feedback");
  const schedule = () => {
    clearTimeout(timer);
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
      // Only the explicit post-creation bridge can continue automatically.
      // The normal installation status always waits for the user's action.
      if (onboarding && response.ok && next.dataset.navigate) {
        const target = new URL(next.dataset.navigate);
        if (
          target.origin !== "https://github.com" ||
          target.username ||
          target.password ||
          target.search ||
          target.hash ||
          !/^\/apps\/[a-z0-9](?:[a-z0-9-]{0,98}[a-z0-9])?\/installations\/new$/.test(
            target.pathname,
          )
        )
          throw new Error("invalid_destination");
        location.replace(target.href);
        return;
      }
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
        (!response.ok && !automatic)
      ) {
        // Keep keyboard focus on the same control when it still exists.
        // Only the user's own action moves it; automatic changes are
        // announced instead.
        const focused = document.activeElement?.id;
        current.replaceWith(next);
        if (form || (!response.ok && !automatic)) {
          const target =
            next.querySelector("#setup-status-title") ??
            next.querySelector("#action-feedback");
          target?.setAttribute("tabindex", "-1");
          target?.focus({ preventScroll: true });
        } else if (focused)
          document.getElementById(focused)?.focus({ preventScroll: true });
      }
      if (form) history.replaceState(null, "", "/setup");
      document.title = doc.title;
      // The announcer sits outside <main>, so it survives replacement; it
      // speaks step changes only, never routine checks.
      const after = heading();
      const announcement = document.getElementById("status-announcement");
      // Submissions and requested failures already move focus to the heading.
      if (
        announcement &&
        after &&
        after !== before &&
        !form &&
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
    if (
      document.visibilityState === "visible" &&
      document.querySelector("main")?.dataset.poll === "true"
    )
      void update(statusPath(), undefined, true);
  });
  schedule();
})();
