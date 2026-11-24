"use strict";

(() => {
const form = document.getElementById("review-settings-form");
if (!form) {
  // Canceled submission and restored pages must release the removal guard.
  let removing = false;
  window.addEventListener("pageshow", () => { removing = false; });
  document.getElementById("remove-overrides-form")?.addEventListener("submit", event => {
    if (event.defaultPrevented) return;
    if (removing || !window.confirm("Remove all repository overrides and inherit every installation setting?")) { event.preventDefault(); return; }
    removing = true;
    setTimeout(() => { if (event.defaultPrevented) removing = false; }, 0);
  });
  document.querySelector(".settings-notice.error")?.focus();
  return;
}
const catalog = Object.fromEntries([...document.querySelectorAll("[data-options-provider]")].map(block => [block.dataset.optionsProvider, Object.fromEntries([...block.querySelectorAll("select")].map(select => [select.dataset.optionsKind, [...select.options].map(option => option.value)]))]));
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

const syncStageAgents = () => {
  for (const row of form.querySelectorAll("[data-stage-id]")) {
    const agent = row.querySelector("[data-stage-agent]");
    if (!agent || agent.value === row.dataset.provider) continue;
    const previousProvider = row.dataset.provider;
    row.dataset.provider = agent.value;
    const id = row.dataset.stageId;
    for (const kind of ["model", "reasoning"]) {
      const choice = document.getElementById(`${id}_${kind}`);
      const value = selectedValue(id, kind);
      const explicitCustom = kind === "model" && choice.value === "__custom__";
      const previousCatalogModel = kind === "model" && !explicitCustom && catalog[previousProvider]?.model.includes(value);
      const values = catalog[agent.value]?.[kind] || [];
      choice.replaceChildren(...values.map(value => new Option(value, value)), new Option(kind === "model" ? "Custom model ID…" : "Custom effort…", "__custom__"));
      if (kind === "model") choice.prepend(new Option("Choose a model…", ""));
      const needsModel = kind === "model" && (!value || (previousCatalogModel && !values.includes(value)));
      choice.value = needsModel ? "" : explicitCustom ? "__custom__" : values.includes(value) ? value : "__custom__";
      document.getElementById(`${id}_${kind}_custom`).value = needsModel ? "" : value;
    }
  }
};
const syncAntigravityVariant = () => {
  for (const row of form.querySelectorAll('[data-provider]')) {
    const id = row.dataset.reviewerId || row.dataset.stageId;
    const model = selectedValue(id, "model");
    const match = model.match(/^Gemini .+ \((Low|Medium|High)\)$/) || model.match(row.dataset.stageId ? /-(low|medium|high)$/ : /^gemini-.+-(low|medium|high)$/);
    const effort = document.getElementById(`${id}_reasoning`);
    const field = document.getElementById(`${id}_effort_field`);
    const fixed = row.dataset.provider === "antigravity" && match ? match[1].toLowerCase() : "";
    field.hidden = !!fixed;
    if (fixed) effort.value = fixed;
    for (const input of field.querySelectorAll("input,select")) input.disabled = !!fixed;
  }
};
syncCustomChoices();
syncAntigravityVariant();
syncCustomChoices();

const boundInheritance = new WeakSet();
const bindInheritance = () => {
for (const checkbox of form.querySelectorAll("[data-inherit]")) {
  if (boundInheritance.has(checkbox)) continue;
  boundInheritance.add(checkbox);
  const fields = document.getElementById(checkbox.dataset.inherit);
  const source = document.getElementById(checkbox.dataset.source);
  let custom = fieldsValue(fields);
  const update = () => {
    const inputs = [...fields.querySelectorAll("input,select")];
    const restore = values => {
      const agent = fields.querySelector("[data-stage-agent]");
      if (agent) {
        agent.value = values[inputs.indexOf(agent)];
        syncStageAgents();
      }
      inputs.forEach((input, index) => {
        if (input.type === "checkbox") input.checked = values[index];
        else {
          // Restore saved choices exactly, including IDs outside the catalog.
          if (input.matches("select[data-choice]") && ![...input.options].some(option => option.value === values[index])) {
            input.add(new Option(values[index], values[index]));
          }
          input.value = values[index];
        }
      });
    };
    if (checkbox.checked) {
      custom = fieldsValue(fields);
      restore(inputs.map(input => input.type === "checkbox" ? input.dataset.default === "true" : input.dataset.default));
    } else {
      restore(custom);
    }
    fields.disabled = checkbox.checked;
    source.textContent = checkbox.checked ? "Inherited from installation" : "Repository override";
 checkbox.closest(".field-inheritance")?.setAttribute("data-inherited", String(checkbox.checked));
    syncStageAgents();
    syncCustomChoices();
    syncAntigravityVariant();
    syncCustomChoices();
  };
  checkbox.addEventListener("change", update);
  fields.disabled = checkbox.checked;
}
};
bindInheritance();

const initial = JSON.stringify(submissionValue(form));
const saveButton = form.querySelector(".settings-save-bar button[type=submit]");
const saveLabel = saveButton.textContent;
let submitting = false;
const changed = () => form.dataset.unsaved === "true" || JSON.stringify(submissionValue(form)) !== initial;
const updateSummary = () => {
  syncStageAgents();
  syncCustomChoices();
  syncAntigravityVariant();
  syncCustomChoices();
  const count = [...form.querySelectorAll("[data-reviewer-enabled]")].filter(input => input.checked).length;
  const inherited = document.getElementById("reviewers_inherit")?.checked;
  const summary = document.getElementById("reviewer-summary");
  summary.textContent = `${count} of ${summary.dataset.max} enabled`;
  const listSource = document.getElementById("reviewer-list-source");
  if (listSource) { listSource.textContent = inherited ? "Inherited from installation" : "Repository override"; listSource.closest(".list-inheritance").dataset.inherited=String(inherited); }
  for (const row of form.querySelectorAll('[data-reviewer-id]')) {
    row.querySelector("fieldset").disabled = !!inherited;

    const label = row.querySelector("[data-reviewer-label]");
    label.setCustomValidity([...label.value].length > 100 ? "Use at most 100 characters for the reviewer label." : "");
  }

  document.getElementById("reviews-paused").hidden = count !== 0;
  document.getElementById("settings-dirty").textContent = changed() ? "Unsaved changes" : "No unsaved changes";
  saveButton.disabled = submitting || !changed();
  form.querySelector(".settings-save-bar").dataset.dirty = String(changed());
  document.getElementById("settings-discard").hidden = !changed();
  const saved = document.querySelector(".settings-notice.success");
  if (saved) saved.hidden = changed();
};
form.addEventListener("click", event => {
 const reset = event.target.closest("[data-reset]");
 if (!reset) return;
 event.preventDefault();
 const control = form.querySelector(`[name="${reset.dataset.reset}"]`);
 if (control && !control.checked) { control.checked=true; control.dispatchEvent(new Event("change", {bubbles:true})); }
});
const listControl = document.getElementById("reviewers_inherit");
// Switching to inheritance replaces the entire list and every reviewer value.
// Keep detached custom rows for an unsaved toggle back; saved reset discards them.
let customRows = [...form.querySelectorAll("[data-reviewer-id]")];
const restoreList = () => {
  customRows = [...form.querySelectorAll("[data-reviewer-id]")];
  for (const row of customRows) row.remove();
  const defaults = document.getElementById("installation-reviewer-rows").content.cloneNode(true);
  for (const row of [...defaults.querySelectorAll("[data-reviewer-id]")]) {
    form.insertBefore(row, form.querySelector(".stage-agents-heading"));
  }
  updateSummary();
};
listControl?.addEventListener("change", () => {
  if (listControl.checked) restoreList();
  else {
    for (const row of form.querySelectorAll("[data-reviewer-id]")) row.remove();
    for (const row of customRows) form.insertBefore(row, form.querySelector(".stage-agents-heading"));
    updateSummary();
  }
});
document.getElementById("reset-reviewer-list")?.addEventListener("click", event => {
  event.preventDefault();
  if (!listControl.checked) { listControl.checked = true; listControl.dispatchEvent(new Event("change", {bubbles:true})); }
});
const customizeList = () => { if (listControl) listControl.checked=false; };
form.addEventListener("input", updateSummary);
form.addEventListener("change", updateSummary);
form.addEventListener("submit", event => {
  if (submitting || !changed()) { event.preventDefault(); return; }
  submitting = true;
  saveButton.disabled = true;
  saveButton.textContent = "Saving…";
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

function addReviewer(provider, values) {
 customizeList();
  const id = "reviewer-" + crypto.randomUUID();
  const row = document.createElement("section");
  row.className = "card settings-reviewer";
  row.dataset.reviewerId = id;
  row.dataset.provider = provider;
  const heading = document.createElement("h3");
  heading.textContent = provider;
  row.append(heading);
  if (listControl) { const source=document.createElement("p"); source.className="badge"; source.textContent="Repository-only reviewer: complete explicit selections required"; row.append(source); }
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
  form.insertBefore(row, form.querySelector(".stage-agents-heading"));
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
  if ((button.dataset.action === "up" && index === 0) || (button.dataset.action === "down" && index === rows.length-1)) return;
  customizeList();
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

// Refresh only catalog options: saved values, custom drafts, inheritance and
// unsaved edits remain in place. No form state is submitted by this operation.
const catalogPanel = document.getElementById("model-catalog-panel");
if (catalogPanel) {
  const button = document.getElementById("refresh-models");
  const notice = document.getElementById("model-catalog-notice");
  let timer, busy = false;
  const showUpdated = element => {
    const timestamp = Number(element.dataset.timestamp);
    element.textContent = timestamp ? `Updated ${new Date(timestamp * 1000).toLocaleString()}` : "Packaged choices";
  };
  catalogPanel.querySelectorAll("[data-catalog-updated]").forEach(showUpdated);
  const applyCatalog = providers => {
    for (const provider of providers) {
      const status = [...catalogPanel.querySelectorAll("[data-catalog-provider]")].find(row => row.dataset.catalogProvider === provider.provider);
      if (!status) continue;
      status.dataset.refreshing = String(provider.refreshing);
      status.querySelector("[data-catalog-message]").textContent = provider.message;
      const updated = status.querySelector("[data-catalog-updated]");
      updated.dataset.timestamp = provider.updated;
      showUpdated(updated);
      if (!provider.updated || !Array.isArray(provider.models) || !Array.isArray(provider.efforts)) continue;
      catalog[provider.provider] = { model: provider.models, reasoning: provider.efforts };
      const roots = [form, document.getElementById("installation-reviewer-rows")?.content].filter(Boolean);
      // Custom cards can be detached while installation inheritance is active.
      const rows = new Set([...customRows, ...roots.flatMap(root => [...root.querySelectorAll("[data-provider]")])]);
      for (const row of rows) {
        if (row.dataset.provider !== provider.provider) continue;
        const id = row.dataset.reviewerId || row.dataset.stageId;
        for (const kind of ["model", "reasoning"]) {
          const choice = row.querySelector(`[id="${id}_${kind}"]`);
          if (!choice) continue;
          const selected = choice.value;
          const emptyModelOption = kind === "model" && (selected === "" || [...choice.options].some(option => option.value === ""));
          const values = [...catalog[provider.provider][kind]];
          // Retain the selected value and installation defaults even when a
          // provider stops advertising them; Custom drafts stay untouched.
          for (const value of [selected, choice.dataset.default]) if (value && value !== "__custom__" && !values.includes(value)) values.push(value);
          choice.replaceChildren(...values.map(value => new Option(value, value)), new Option(kind === "model" ? "Custom model ID…" : "Custom effort…", "__custom__"));
          if (emptyModelOption) choice.prepend(new Option("Choose a model…", ""));
          choice.value = selected;
        }
      }
    }
    schedulePoll();
  };
  const refresh = async manual => {
    if (busy) return;
    busy = true; button.disabled = true; button.setAttribute("aria-busy", "true");
    clearTimeout(timer);
    try {
      const response = await fetch(manual ? "/settings/models/refresh" : "/settings/models", { method: manual ? "POST" : "GET", credentials: "same-origin", ...(manual ? { headers: { "Content-Type": "application/x-www-form-urlencoded" }, body: new URLSearchParams({ csrf: catalogPanel.dataset.csrf }) } : {}) });
      const data = await response.json();
      if (!Array.isArray(data.providers)) throw new Error("invalid catalog response");
      applyCatalog(data.providers);
      notice.textContent = response.ok ? "" : "Some model choices could not be refreshed. See each provider above; retry shortly.";
    } catch {
      notice.textContent = "Model choices could not be refreshed. Your selections are unchanged; retry shortly.";
      // Do not leave a progress indicator stranded after a transport failure.
      schedulePoll();
    } finally { busy = false; button.disabled = false; button.removeAttribute("aria-busy"); }
  };
  function schedulePoll() {
    clearTimeout(timer);
    if (!document.hidden && catalogPanel.querySelector('[data-refreshing="true"]')) timer = setTimeout(() => refresh(false), 5000);
  }
  button.addEventListener("click", () => refresh(true));
  document.addEventListener("visibilitychange", schedulePoll);
  schedulePoll();
}

document.getElementById("remove-overrides-form")?.addEventListener("submit", event => {
  const message = "Remove all repository overrides and inherit every installation setting?" +
    (changed() ? " Your unsaved changes on this page will also be discarded." : "");
  if (submitting || !window.confirm(message)) { event.preventDefault(); return; }
  submitting = true;
});
})();
