"use strict";

const form = document.getElementById("review-settings-form");
const fieldsValue = (fields) => [...fields.querySelectorAll("input")].map(input => input.type === "checkbox" ? input.checked : input.value);

const syncAntigravityVariant = () => {
  const model = document.getElementById("antigravity_model").value.trim();
  const match = model.match(/^Gemini .+ \((Low|Medium|High)\)$/) || model.match(/^gemini-.+-(low|medium|high)$/);
  const effort = document.getElementById("antigravity_reasoning");
  const fixed = match ? match[1].toLowerCase() : "";
  document.getElementById("antigravity_effort_field").hidden = !!fixed;
  effort.readOnly = !!fixed;
  effort.required = !fixed;
  if (fixed) effort.value = fixed;
};
syncAntigravityVariant();

for (const checkbox of document.querySelectorAll("[data-inherit]")) {
  const fields = document.getElementById(checkbox.dataset.inherit);
  const source = document.getElementById(checkbox.dataset.source);
  let custom = fieldsValue(fields);
  const update = () => {
    if (checkbox.checked) {
      custom = fieldsValue(fields);
      for (const input of fields.querySelectorAll("input")) {
        if (input.type === "checkbox") input.checked = input.dataset.default === "true";
        else input.value = input.dataset.default;
      }
    } else {
      [...fields.querySelectorAll("input")].forEach((input, index) => {
        if (input.type === "checkbox") input.checked = custom[index];
        else input.value = custom[index];
      });
    }
    fields.disabled = checkbox.checked;
    source.textContent = checkbox.checked ? "Installation default" : "Repository override";
    syncAntigravityVariant();
  };
  checkbox.addEventListener("change", update);
  fields.disabled = checkbox.checked;
}

const initial = JSON.stringify(fieldsValue(form));
const saveButton = form.querySelector("button[type=submit]");
const saveLabel = saveButton.textContent;
let submitting = false;
const changed = () => form.dataset.unsaved === "true" || JSON.stringify(fieldsValue(form)) !== initial;
const updateSummary = () => {
  syncAntigravityVariant();
  const count = [...form.querySelectorAll("[data-reviewer-enabled]")].filter(input => input.checked).length;
  document.getElementById("reviewer-summary").textContent = `${count} of 4 enabled`;
  document.getElementById("reviews-paused").hidden = count !== 0;
  document.getElementById("settings-dirty").textContent = changed() ? "Unsaved changes" : "No unsaved changes";
  form.querySelector("button[type=submit]").disabled = !changed();
  form.querySelector(".settings-save-bar").dataset.dirty = String(changed());
  document.getElementById("settings-discard").hidden = !changed();
  const saved = document.querySelector(".settings-notice.success");
  if (saved) saved.hidden = changed();
};
form.addEventListener("input", updateSummary);
form.addEventListener("change", updateSummary);
form.addEventListener("submit", () => {
  submitting = true;
  const button = form.querySelector("button[type=submit]");
  button.disabled = true;
  button.textContent = "Saving…";
  document.getElementById("settings-dirty").textContent = "Saving your settings…";
});
window.addEventListener("beforeunload", event => {
  if (!submitting && changed()) { event.preventDefault(); event.returnValue = ""; }
});
document.getElementById("settings-discard").addEventListener("click", event => {
  if (changed() && !window.confirm("Discard all unsaved changes on this page?")) { event.preventDefault(); return; }
  submitting = true;
});
const scope = document.getElementById("repository");
const loadedScope = scope.value;
scope.addEventListener("change", () => {
  if (changed() && !window.confirm("Discard unsaved changes and open the selected settings?")) { scope.value = loadedScope; return; }
  submitting = true;
  scope.form.requestSubmit();
});
scope.form.querySelector("button").hidden = true;
document.getElementById("scope-switch-help").hidden = false;
window.addEventListener("pageshow", () => {
  submitting = false;
  saveButton.textContent = saveLabel;
  updateSummary();
});
updateSummary();
document.querySelector(".settings-notice.error")?.focus();
