"use strict";
(() => {
const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];

const rail = JSON.parse($("#railboot").textContent);
renderRail($("#rail"), { groups: rail.groups, highlighted: rail.highlighted, active: "settings", settings: true });

const form = $("#settings");
const status = $("#status");
const saveButton = $("#save");
const resetButton = $("#reset");
let dirty = false;

function say(text, cls = "") {
  status.className = "note " + cls;
  status.textContent = text;
}
function markDirty() {
  dirty = true;
  saveButton.disabled = resetButton.disabled = false;
  say("You have unsaved changes.");
}

/* Sections */
const ICON_FOR = { sync: ICONS.sync, jira: ICONS.jira, github: ICONS.github, git: ICONS.git, term: ICONS.term, server: ICONS.server, theme: ICONS.sunS };
const secs = $$(".s-sec");
$("#s-nav").innerHTML = secs.map(s => `<button type="button" data-sec="${esc(s.dataset.sec)}">${ICON_FOR[s.dataset.icon] ?? ""}${esc(s.dataset.title)}</button>`).join("");
function showSec(name) {
  if (!secs.some(s => s.dataset.sec === name)) name = secs[0].dataset.sec;
  for (const s of secs) s.classList.toggle("on", s.dataset.sec === name);
  for (const b of $$("#s-nav button")) {
    if (b.dataset.sec === name) b.setAttribute("aria-current", "page");
    else b.removeAttribute("aria-current");
  }
  history.replaceState(null, "", "#" + name);
}
$("#s-nav").addEventListener("click", e => {
  const b = e.target.closest("[data-sec]");
  if (b) showSec(b.dataset.sec);
});
showSec(location.hash.slice(1));

/* Repository and organization rows */
const rowIcons = root => {
  for (const n of $$(".trash", root)) n.innerHTML = ICONS.trash;
  for (const n of $$(".undo", root)) n.innerHTML = ICONS.undo;
};
rowIcons(document);
for (const [button, template] of [["add-repo", "repo-row"], ["add-org", "org-row"]]) {
  const add = document.getElementById(button);
  add.addEventListener("click", () => {
    add.before(document.getElementById(template).content.cloneNode(true));
    const row = add.previousElementSibling;
    rowIcons(row);
    row.querySelector("input").focus();
    markDirty();
  });
}
function labelRemove(row) {
  const name = row.querySelector("[data-field=name]").value.trim() || (row.classList.contains("org") ? "this organization" : "this repo");
  const label = row.classList.contains("removed") ? "Keep " + name : "Remove " + name;
  const button = row.querySelector(".remove");
  button.title = label;
  button.setAttribute("aria-label", label);
}
for (const section of [$("#repos"), $("#orgs")]) {
  section.addEventListener("input", e => {
    if (!e.target.dataset.field) return;
    e.target.title = e.target.value;
    if (e.target.dataset.field === "name") labelRemove(e.target.closest(".repo"));
  });
  section.addEventListener("click", e => {
    if (!e.target.closest(".remove")) return;
    const row = e.target.closest(".repo");
    const inputs = row.querySelectorAll("input");
    if (![...inputs].some(i => i.value.trim())) {
      row.remove();
      return markDirty();
    }
    const removed = row.classList.toggle("removed");
    for (const i of inputs) i.disabled = removed;
    labelRemove(row);
    markDirty();
  });
}

/* Appearance */
for (const [sw, text] of [["#embed_source_pages", "#emb-text"], ["#auto_refresh", "#auto-text"]]) {
  const el = $(sw);
  el.addEventListener("click", () => {
    const on = el.getAttribute("aria-checked") !== "true";
    el.setAttribute("aria-checked", on);
    $(text).textContent = on ? "On" : "Off";
    markDirty();
  });
}
const embed = $("#embed_source_pages");
const THEMES = [["auto", "Auto", ICONS.autoS], ["light", "Light", ICONS.sunS], ["dark", "Dark", ICONS.moonS]];
function drawThemes() {
  const cur = window.taskboardTheme.get();
  $("#theme-seg").innerHTML = THEMES.map(([v, l, ic]) => `<button type="button" role="radio" data-th="${v}" aria-checked="${cur === v}">${ic}${l}</button>`).join("");
}
$("#theme-seg").addEventListener("click", e => {
  const b = e.target.closest("[data-th]");
  if (b) window.taskboardTheme.set(b.dataset.th);
});
document.addEventListener("themechange", drawThemes);
drawThemes();

/* Saving */
const val = name => form.elements[name].value.trim();
const lines = name => val(name).split("\n").map(s => s.trim()).filter(Boolean);
function buildConfig() {
  return {
    listen: val("listen"),
    allowed_hosts: lines("allowed_hosts"),
    tls_listen: val("tls_listen"),
    tls_dir: val("tls_dir"),
    revoked_certs: lines("revoked_certs"),
    poll_interval: val("poll_interval"),
    manual_refresh: $("#auto_refresh").getAttribute("aria-checked") !== "true",
    refresh_timeout: val("refresh_timeout"),
    project_keys: val("project_keys").split(/[\s,]+/).filter(Boolean),
    merged_pr_days: Number(val("merged_pr_days")),
    done_days: Number(val("done_days")),
    attach_command: lines("attach_command"),
    agent_command: val("agent_command"),
    agent_resume_command: val("agent_resume_command"),
    tmux_session: val("tmux_session"),
    repos_dir: val("repos_dir"),
    worktree_dir: val("worktree_dir"),
    worktree_links: lines("worktree_links"),
    embed_source_pages: embed.getAttribute("aria-checked") === "true",
    github: {
      organizations: $$("#orgs .org:not(.removed) [data-field=name]").map(i => i.value.trim()).filter(Boolean),
      ignore_assigned_authors: val("github.ignore_assigned_authors").split(/[\s,]+/).filter(Boolean),
    },
    jira: { base_url: val("jira.base_url"), jql: val("jira.jql"), done_jql: val("jira.done_jql") },
    repos: $$("#repos .repo:not(.removed)").map(row => {
      const f = n => row.querySelector(`[data-field=${n}]`).value.trim();
      return { name: f("name"), path: f("path"), plans_dir: f("plans_dir"), base_branch: f("base_branch") };
    }).filter(r => r.name || r.path),
  };
}
form.addEventListener("input", markDirty);
form.addEventListener("submit", async e => {
  e.preventDefault();
  if (!form.reportValidity()) {
    const bad = form.querySelector(":invalid");
    showSec(bad.closest(".s-sec").dataset.sec);
    return bad.reportValidity();
  }
  saveButton.disabled = true;
  say("Saving");
  try {
    const res = await fetch("/settings", {
      method: "POST",
      headers: { "X-Taskboard": "1", "Content-Type": "application/json" },
      body: JSON.stringify(buildConfig()),
    });
    if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
    const { restart } = await res.json();
    for (const row of $$(".repo.removed")) row.remove();
    dirty = false;
    resetButton.disabled = true;
    say("Saved. The board is refreshing." + (restart ? " Restart taskboard to use the new listen address." : ""), "ok");
  } catch (err) {
    saveButton.disabled = false;
    say("Not saved: " + err.message, "error");
  }
});
resetButton.addEventListener("click", () => location.reload());
$("#copy-json").addEventListener("click", () => {
  try { navigator.clipboard.writeText(JSON.stringify(buildConfig(), null, 2)).catch(() => {}); } catch {}
  say("Settings copied as JSON.", "ok");
});
addEventListener("beforeunload", e => { if (dirty) e.preventDefault(); });
})();
