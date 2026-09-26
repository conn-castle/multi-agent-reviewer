"use strict";

const form = document.getElementById("review-settings-form");
const fieldsValue = (fields) => [...fields.querySelectorAll("input[name],select[name]")].map(input => input.type === "checkbox" ? input.checked : input.value);
// Inactive custom inputs stay in place for inheritance restore-by-index, but
// they are not submitted, so they must not keep the page dirty.
const submissionValue = (fields) => [...fields.querySelectorAll("input[name],select[name]")].map(input => {
  if (input.type === "checkbox") return input.checked;
  if (input.id.endsWith("_custom")) {
    const choice = document.getElementById(input.id.slice(0, -"_custom".length));
    if (!choice || choice.value !== "__custom__") return "";
  }
  return input.value;
});

const selectedValue = (id, kind) => {
  const choice = document.getElementById(`${id}_${kind}`);
  return choice.value === "__custom__" ? document.getElementById(`${id}_${kind}_custom`).value.trim() : choice.value;
};
const syncCustomChoices = () => {
  for (const choice of form.querySelectorAll("select[data-choice]")) {
    const custom = document.getElementById(`${choice.id}_custom`);
    const show = choice.value === "__custom__";
    custom.hidden = !show;
    custom.required = show;
    custom.previousElementSibling.hidden = !show;
  }
};

const syncAntigravityVariant = () => {
  for (const row of form.querySelectorAll('[data-provider="antigravity"]')) {
    const id = row.dataset.reviewerId;
    const model = selectedValue(id, "model");
    const match = model.match(/^Gemini .+ \((Low|Medium|High)\)$/) || model.match(/^gemini-.+-(low|medium|high)$/);
    const effort = document.getElementById(`${id}_reasoning`);
    const field = document.getElementById(`${id}_effort_field`);
    const fixed = match ? match[1].toLowerCase() : "";
    field.hidden = !!fixed;
    if (fixed) effort.value = fixed;
    for (const input of field.querySelectorAll("input,select")) input.disabled = !!fixed;
  }
};
syncCustomChoices();
syncAntigravityVariant();
syncCustomChoices();

for (const checkbox of document.querySelectorAll("[data-inherit]")) {
  const fields = document.getElementById(checkbox.dataset.inherit);
  const source = document.getElementById(checkbox.dataset.source);
  let custom = fieldsValue(fields);
  const update = () => {
    if (checkbox.checked) {
      custom = fieldsValue(fields);
      for (const input of fields.querySelectorAll("input,select")) {
        if (input.type === "checkbox") input.checked = input.dataset.default === "true";
        else input.value = input.dataset.default;
      }
    } else {
      [...fields.querySelectorAll("input,select")].forEach((input, index) => {
        if (input.type === "checkbox") input.checked = custom[index];
        else input.value = custom[index];
      });
    }
    fields.disabled = checkbox.checked;
    source.textContent = checkbox.checked ? "Installation default" : "Repository override";
    syncCustomChoices();
    syncAntigravityVariant();
    syncCustomChoices();
  };
  checkbox.addEventListener("change", update);
  fields.disabled = checkbox.checked;
}

const initial = JSON.stringify(submissionValue(form));
const saveButton = form.querySelector("button[type=submit]");
const saveLabel = saveButton.textContent;
let submitting = false;
const changed = () => form.dataset.unsaved === "true" || JSON.stringify(submissionValue(form)) !== initial;
const updateSummary = () => {
  syncCustomChoices();
  syncAntigravityVariant();
  syncCustomChoices();
  const count = [...form.querySelectorAll("[data-reviewer-enabled]")].filter(input => input.checked).length;
  const inherited = document.getElementById("reviewers_inherit")?.checked;
  const summary = document.getElementById("reviewer-summary");
  summary.textContent = inherited ? "Using installation reviewer list" : `${count} of ${summary.dataset.max} enabled`;
  for (const row of form.querySelectorAll('[data-reviewer-id]')) {
    row.hidden = !!inherited;
    row.querySelector("fieldset").disabled = !!inherited;
    const label = row.querySelector("[data-reviewer-label]");
    label.setCustomValidity([...label.value].length > 100 ? "Use at most 100 characters for the reviewer label." : "");
  }
  document.getElementById("reviewer-add-controls").hidden = !!inherited;
  document.getElementById("reviews-paused").hidden = !!inherited || count !== 0;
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
if (scope) {
  const loadedScope = scope.value;
  scope.addEventListener("change", () => {
    if (changed() && !window.confirm("Discard unsaved changes and open the selected settings?")) { scope.value = loadedScope; return; }
    submitting = true;
    scope.form.requestSubmit();
  });
  scope.form.querySelector("button").hidden = true;
  document.getElementById("scope-switch-help").hidden = false;
}
window.addEventListener("pageshow", () => {
  submitting = false;
  saveButton.textContent = saveLabel;
  updateSummary();
});
updateSummary();
document.querySelector(".settings-notice.error")?.focus();

const defaults = Object.fromEntries([...document.querySelectorAll("#new-reviewer-provider option")].map(option => [option.value,[option.dataset.model,option.dataset.reasoning]]));
const catalog = Object.fromEntries([...document.querySelectorAll("[data-options-provider]")].map(block => [block.dataset.optionsProvider, Object.fromEntries([...block.querySelectorAll("select")].map(select => [select.dataset.optionsKind, [...select.options].map(option => option.value)]))]));
function addReviewer(provider, values) {
  const id = "reviewer-" + crypto.randomUUID();
  const row = document.createElement("section");
  row.className = "card settings-reviewer";
  row.dataset.reviewerId = id;
  row.dataset.provider = provider;
  const heading = document.createElement("h3");
  heading.textContent = provider;
  row.append(heading);
  const fields = document.createElement("fieldset");
  row.append(fields);
  const input = (name, title, value, type = "text") => {
    const block = document.createElement("div");
    if (name === "reasoning") block.id = `${id}_effort_field`;
    const element = document.createElement("input");
    element.type = type;
    element.name = name === "order" ? "reviewer_order" : `${id}_${name}`;
    element.id = `${id}_${name}`;
    element.value = String(value);
    if (name === "label") element.dataset.reviewerLabel = "";
    if (type === "checkbox") { element.value = "on"; element.checked = !!value; element.dataset.reviewerEnabled = ""; }
    if (type !== "hidden") {
      const label = document.createElement("label"); label.htmlFor = element.id; label.textContent = title; block.append(label);
      if (type !== "checkbox") element.required = true;
    }
    block.append(element); fields.append(block);
  };
  input("order", "", id, "hidden");
  input("provider", "", provider, "hidden");
  input("label", "Label", values?.label || provider);
  input("enabled", "Reviewer enabled", values?.enabled ?? true, "checkbox");
  const choice = (kind, title, value, options, customAllowed = true) => {
    const block = document.createElement("div");
    if (kind === "reasoning") block.id = `${id}_effort_field`;
    const label = document.createElement("label"); label.htmlFor = `${id}_${kind}`; label.textContent = title; block.append(label);
    const select = document.createElement("select");
    select.name = select.id = `${id}_${kind}`;
    select.required = true;
    for (const item of options) select.add(new Option(item, item));
    if (value && !options.includes(value)) select.add(new Option(value, value));
    if (customAllowed) {
      select.dataset.choice = kind;
      select.add(new Option(kind === "model" ? "Custom model ID…" : "Custom effort…", "__custom__"));
      select.value = value;
      const customLabel = document.createElement("label"); customLabel.htmlFor = `${select.id}_custom`; customLabel.textContent = kind === "model" ? "Custom model ID" : "Custom effort"; customLabel.hidden = select.value !== "__custom__"; block.append(select, customLabel);
      const custom = document.createElement("input"); custom.name = custom.id = `${select.id}_custom`; custom.value = value; custom.hidden = customLabel.hidden; custom.required = !custom.hidden; custom.maxLength = kind === "model" ? 140 : 32; block.append(custom);
    } else { select.value = value; block.append(select); }
    fields.append(block);
  };
  choice("model", provider === "antigravity" ? "Model variant" : "Model", values?.model || defaults[provider][0], catalog[provider].model);
  choice("reasoning", "Reasoning effort", values?.reasoning || defaults[provider][1], catalog[provider].reasoning);
  if (provider === "claude") choice("review_intensity", "Review intensity", values?.intensity || "medium", ["low", "medium", "high"], false);
  const actions = document.createElement("div"); actions.className = "actions"; actions.dataset.reviewerActions = "";
  for (const [action, title] of [["duplicate","Duplicate"],["up","Move up"],["down","Move down"],["remove","Remove"]]) {
    const button = document.createElement("button"); button.type = "button"; button.dataset.action = action; button.textContent = title; actions.append(button);
  }
  row.append(actions);
  form.insertBefore(row, form.querySelector(".synthesis-heading"));
  updateSummary();
  row.querySelector(`#${id}_label`).focus();
  return row;
}
document.getElementById("add-reviewer").addEventListener("click", () => addReviewer(document.getElementById("new-reviewer-provider").value));
form.addEventListener("click", event => {
  const button = event.target.closest("button[data-action]");
  if (!button) return;
  const row = button.closest("[data-reviewer-id]");
  const id = row.dataset.reviewerId;
  const rows = [...form.querySelectorAll("[data-reviewer-id]")];
  const index = rows.indexOf(row);
  const value = key => row.querySelector(`[name="${id}_${key}"]`)?.value;
  if (button.dataset.action === "remove") row.remove();
  if (button.dataset.action === "up" && index > 0) rows[index-1].before(row);
  if (button.dataset.action === "down" && index < rows.length-1) rows[index+1].after(row);
  if (button.dataset.action === "duplicate") {
    const copy = addReviewer(row.dataset.provider, {label:value("label")+" copy",model:selectedValue(id,"model"),reasoning:selectedValue(id,"reasoning"),intensity:value("review_intensity"),enabled:row.querySelector("[data-reviewer-enabled]").checked});
    row.after(copy);
  }
  updateSummary();
});
