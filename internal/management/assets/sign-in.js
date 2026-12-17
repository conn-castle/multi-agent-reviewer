(() => {
  const form = document.querySelector("[data-sign-in-form]");
  if (!form) return;
  const button = form.querySelector("button");
  const label = form.querySelector("[data-sign-in-label]");
  const spinner = form.querySelector(".sign-in-spinner");
  // The busy form can defer its label change, so progress is announced here.
  const status = document.querySelector("[data-sign-in-status]");
  const recovery = document.querySelector("[data-sign-in-recovery]");
  let hint;
  form.addEventListener("submit", (event) => {
    if (button.disabled) {
      event.preventDefault();
      return;
    }
    button.disabled = true;
    form.setAttribute("aria-busy", "true");
    label.textContent = "Connecting to GitHub…";
    if (spinner) spinner.hidden = false;
    status.textContent = "Connecting to GitHub…";
    // The sign-in request can take a while, so this page never re-enables it
    // on its own. If the handoff was stopped, the reload link starts over with
    // a fresh page load.
    hint = setTimeout(() => {
      recovery.hidden = false;
      status.textContent = recovery.textContent.trim();
    }, 10000);
  });
  // Back/forward navigation can restore the page with its pending UI intact.
  // Fresh loads start enabled; the form's autocomplete="off" stops Firefox
  // from restoring its disabled state there.
  window.addEventListener("pageshow", (event) => {
    if (!event.persisted) return;
    clearTimeout(hint);
    button.disabled = false;
    form.removeAttribute("aria-busy");
    label.textContent = "Sign in with GitHub";
    if (spinner) spinner.hidden = true;
    status.textContent = "";
    recovery.hidden = true;
  });
})();
