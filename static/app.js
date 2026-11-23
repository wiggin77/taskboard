"use strict";
// The board page. The server sends one state object (see view.go); this script draws the list or board and
// the detail pane from it, and asks /state again when /version reports a change. Every value that came from
// Jira or GitHub goes through esc() or safeURL() before it reaches innerHTML.
(() => {
const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];

let S = JSON.parse($("#boot").textContent);
let byId = new Map();
let sigs = new Map();
let hl = new Set();
const view = { filter: "all", selected: null, tab: "summary", query: "" };
let layout = "list";
try { layout = localStorage.getItem("taskboard.layout") === "board" ? "board" : "list"; } catch {}
let summaryOnly = false;
try { summaryOnly = localStorage.getItem("taskboard.embedSummary") === "1"; } catch {}

/* The last tab each item had open, kept per browser. Summary is the default, so it is not stored. */
const TABS = ["summary", "pr", "jira", "term"];
const lastTab = new Map();
try {
  for (const [id, t] of Object.entries(JSON.parse(localStorage.getItem("taskboard.tabs") || "{}"))) if (TABS.includes(t)) lastTab.set(id, t);
} catch {}
function saveTabs() {
  try { localStorage.setItem("taskboard.tabs", JSON.stringify(Object.fromEntries(lastTab))); } catch {}
}
function rememberTab() {
  if (!view.selected || (lastTab.get(view.selected) ?? "summary") === view.tab) return;
  if (view.tab === "summary") lastTab.delete(view.selected);
  else lastTab.set(view.selected, view.tab);
  saveTabs();
}

const details = new Map();
let detailTimer = 0;
let termOpened = false;
const termStarted = new Map(); // item id -> when a start from this page began
const termSeen = new Set();

const timeFormat = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });
const fullTime = ts => new Date(ts).toLocaleString();
function ago(ts) {
  const s = (Date.now() - new Date(ts)) / 1000;
  if (s < 60) return "just now";
  if (s < 3600) return Math.floor(s / 60) + "m ago";
  if (s < 86400) return Math.floor(s / 3600) + "h ago";
  if (s < 86400 * 30) return Math.floor(s / 86400) + "d ago";
  return new Date(ts).toLocaleDateString(undefined, { month: "short", day: "numeric", year: s > 86400 * 330 ? "numeric" : undefined });
}
const timeHTML = ts => ts ? `<time datetime="${esc(ts)}" data-ago title="${esc(fullTime(ts))}">${esc(ago(ts))}</time>` : "";

/* State */
function index() {
  byId = new Map(S.items.map(i => [i.id, i]));
  hl = new Set(S.highlights);
}
function validFilter(f) {
  if (f === "all") return true;
  if (f === "highlighted") return S.items.some(i => hl.has(i.id));
  return S.groups.some(g => g.id === f);
}
function filterLabel() {
  if (view.filter === "all") return "All";
  if (view.filter === "highlighted") return "Highlighted";
  return S.groups.find(g => g.id === view.filter)?.name ?? "All";
}
function hay(it) {
  return [it.title, it.key, it.repo, it.jira?.key, it.pr ? "#" + it.pr.number : "", it.author, it.stage].join(" ").toLowerCase();
}
// Groups with their matching items. An item in two groups (an epic with work of its own) shows once when several groups show.
function sections(all) {
  const q = view.query.trim().toLowerCase();
  const several = all || view.filter === "all" || view.filter === "highlighted";
  const seen = new Set();
  const out = [];
  for (const g of S.groups) {
    if (!all && !several && view.filter !== g.id) continue;
    const items = [];
    for (const id of g.ids) {
      const it = byId.get(id);
      if (!it || (several && seen.has(id)) || (q && !hay(it).includes(q))) continue;
      if (view.filter === "highlighted" && !hl.has(id)) continue;
      seen.add(id);
      items.push(it);
    }
    if (items.length) out.push({ g, items });
  }
  return out;
}

/* Hash */
function readHash() {
  const p = new URLSearchParams(location.hash.slice(1));
  return { g: p.get("g"), i: p.get("i"), t: p.get("t") };
}
function writeHash() {
  const p = new URLSearchParams();
  if (view.filter !== "all") p.set("g", view.filter);
  if (view.selected) {
    p.set("i", view.selected);
    if (view.tab !== "summary") p.set("t", view.tab);
  }
  const h = p.toString();
  history.replaceState(null, "", location.pathname + (h ? "#" + h : ""));
}

/* Small pieces of markup */
const TONE = { fail: "err", needs: "warn", ok: "ok", active: "info", idle: "" };
const stageChip = it => `<span class="chip ${TONE[it.tone] ?? ""}">${esc(it.stage)}</span>`;
const repoLabel = it => it.repo ? `<span class="repo">${ICONS.git}${esc(it.repo)}</span>` : "";
const keyBox = it => it.key ? `<span class="key">${esc(it.key)}</span>` : "";
const CI = { failing: ["err", "CI failing"], pending: ["warn", "CI running"], passing: ["ok", "CI passing"] };
function ciChip(it) {
  const m = it.pr?.state === "open" && CI[it.pr.ci];
  return m ? `<span class="chip ${m[0]}"><span class="dot"></span>${m[1]}</span>` : "";
}
function prBadge(it) {
  const p = it.pr;
  if (!p) return it.kind === "task" && !it.noTicket ? '<span class="chip dashed">No PR</span>' : "";
  const m = p.state === "open" && CI[p.ci];
  return `<span class="chip ${m ? m[0] : ""}" ${m ? `title="${m[1]}"` : ""}>${ICONS.github}#${p.number}</span>`;
}
function jiraBadge(it) {
  if (it.jira) return `<span class="chip">${ICONS.jira}${esc(it.jira.key)}</span>`;
  return it.kind === "task" ? `<span class="chip dashed">${ICONS.jira}No ticket</span>` : "";
}
function epicBadges(it) {
  if (!it.epic) return "";
  const n = it.epic.open + it.epic.done;
  return `<span class="chip info">Epic</span>${n ? `<span class="chip">${it.epic.open} open${it.epic.done ? `, ${it.epic.done} done` : ""}</span>` : ""}`;
}
const sessionBadge = it => it.session ? `<span class="chip ok" title="A session is running">${ICONS.term}Session</span>` : "";
const metaChips = it => [repoLabel(it), prBadge(it), jiraBadge(it), epicBadges(it), sessionBadge(it)].join("");
const markBtn = it => S.canAct
  ? `<button type="button" class="mark" data-highlight="${esc(it.id)}" aria-pressed="${hl.has(it.id)}" data-tip="${hl.has(it.id) ? "Remove highlight" : "Highlight"}" aria-label="${hl.has(it.id) ? "Remove highlight" : "Highlight"}">${ICONS.bookmark}</button>`
  : "";
const card = (title, body) => `<div class="card"><h3>${title}</h3><div class="body">${body}</div></div>`;
const kv = rows => `<dl class="kv">${rows.filter(Boolean).map(([k, v]) => `<dt>${k}</dt><dd>${v}</dd>`).join("")}</dl>`;
/* The tab groups extension opens a link with data-group in the browser tab group of that ticket. Links in the
   detail pane belong to the open item's group unless the call names another. */
let linkGroup = "";
const ext = (url, label, cls = "", group = linkGroup) => {
  const u = safeURL(url);
  return u ? `<a class="${cls}" href="${esc(u)}" target="${esc(u)}" data-tab${group ? ` data-group="${esc(group)}"` : ""}>${label}</a>` : label;
};
const initials = n => String(n ?? "").split(/\s+/).filter(Boolean).slice(0, 2).map(w => w[0].toUpperCase()).join("");
const person = n => n ? `<span class="avatar">${esc(initials(n))}</span>${esc(n)}` : "";

/* Rail */
function drawRail() {
  renderRail($("#rail"), {
    groups: S.groups,
    highlighted: S.items.filter(i => hl.has(i.id)).length,
    active: view.filter,
    settings: S.canAct,
  });
}

/* Status bar */
let refreshing = S.refreshing;
function drawStatus() {
  for (const [u, b] of [["#updated", "#refresh"], ["#updated2", "#refresh2"]]) {
    const el = $(u);
    el.textContent = S.updated ? "Updated " + timeFormat.format(new Date(S.updated)) + (refreshing ? ", refreshing" : "") : "Loading. The first refresh is running.";
    if (S.asOf?.length) {
      const stale = document.createElement("span");
      stale.className = "asof";
      stale.title = "These sources failed or are paused, so the board shows their last good data";
      stale.textContent = " · " + S.asOf.join(", ");
      el.append(stale);
    }
    el.classList.toggle("refreshing", refreshing);
    const btn = $(b);
    btn.innerHTML = ICONS.refresh;
    btn.disabled = refreshing;
    const label = refreshing ? "Refreshing" : "Refresh now";
    btn.title = label;
    btn.setAttribute("aria-label", label);
  }
}
function drawErrors() {
  const html = S.errors?.length
    ? `<div class="banner" role="status"><p>Some sources failed. The board shows their last good data where it has it.</p><ul>${S.errors.map(e => `<li>${esc(e)}</li>`).join("")}</ul></div>`
    : "";
  const notes = S.notices?.length ? `<div class="banner notes" role="status">${S.notices.map(n => `<p>${esc(n)}</p>`).join("")}</div>` : "";
  $("#errors").innerHTML = html;
  $("#errors2").innerHTML = html;
  $("#notices").innerHTML = notes;
  $("#notices2").innerHTML = notes;
}

/* List */
function emptyHTML() {
  if (!S.updated) return '<li class="empty"><strong>Loading</strong>The first refresh is running.</li>';
  if (!S.groups.length) return '<li class="empty"><strong>No tasks yet</strong>Check the Jira query, project keys and repositories in Settings.</li>';
  return '<li class="empty"><strong>Nothing here</strong>Try another group or clear the search.</li>';
}
function rowHTML(it) {
  return `<li class="row" role="presentation">
    <div class="item" role="option" tabindex="0" data-id="${esc(it.id)}" aria-selected="${view.selected === it.id}">
      <div class="row1">${timeHTML(it.updated)}${stageChip(it)}</div>
      <div class="title">${keyBox(it)}${esc(it.title)}</div>
      <div class="meta">${metaChips(it)}</div>
    </div>${markBtn(it)}</li>`;
}
function drawList() {
  const secs = sections(false);
  const n = secs.reduce((a, s) => a + s.items.length, 0);
  $("#listTitle").textContent = filterLabel();
  $("#listCount").textContent = n + (n === 1 ? " item" : " items");
  const list = $("#items");
  const top = list.scrollTop;
  const heads = view.filter === "all" || view.filter === "highlighted";
  list.innerHTML = n
    ? secs.map(s => (heads ? `<li class="group-h" role="presentation">${esc(s.g.name)}<span class="chip">${s.items.length}</span></li>` : "") + s.items.map(rowHTML).join("")).join("")
    : emptyHTML();
  list.scrollTop = top;
}

/* Board */
const COL_COLOR = {
  "needs-you": "var(--warn)", reviews: "var(--primary)", "waiting-on-others": "var(--primary)", "in-progress": "var(--primary)",
  "needs-clean-up": "var(--warn)", epics: "var(--merged)", "not-started": "var(--text-2)", "other-repos": "var(--text-2)", done: "var(--ok)",
};
function kcard(it) {
  return `<div class="kcard${view.selected === it.id ? " sel" : ""}" role="button" tabindex="0" data-id="${esc(it.id)}">
    <div class="ktitle">${keyBox(it)}${esc(it.title)}</div>
    <div class="meta">${repoLabel(it)}</div>
    <div class="meta">${stageChip(it)}${prBadge(it)}${jiraBadge(it)}${epicBadges(it)}</div>
    <div class="meta kfoot"><span class="kright">${timeHTML(it.updated)}</span></div>
    ${markBtn(it)}</div>`;
}
function drawBoard() {
  const secs = sections(true);
  const n = secs.reduce((a, s) => a + s.items.length, 0);
  $("#bTitle").textContent = filterLabel();
  $("#bCount").textContent = n + (n === 1 ? " item" : " items");
  const b = $("#board");
  const left = b.scrollLeft;
  b.innerHTML = secs.length
    ? secs.map(s => `<section class="col" data-g="${esc(s.g.id)}" aria-label="${esc(s.g.name)}"><header class="col-h"><span class="cdot" style="--c:${COL_COLOR[s.g.id] ?? "var(--text-2)"}"></span><h2>${esc(s.g.name)}</h2><span class="chip">${s.items.length}</span></header><div class="col-b">${s.items.map(kcard).join("")}</div></section>`).join("")
    : `<div class="empty grow-1">${emptyHTML().replace(/<\/?li[^>]*>/g, "")}</div>`;
  b.scrollLeft = left;
}
function focusColumn() {
  if (layout !== "board") return;
  const col = $(`.col[data-g="${CSS.escape(view.filter)}"]`);
  if (!col) return;
  col.scrollIntoView({ inline: "start", block: "nearest" });
  col.classList.add("focus");
  setTimeout(() => col.classList.remove("focus"), 1200);
}
function drawItems() {
  drawList();
  drawBoard();
}

/* Detail */
const ghURL = it => safeURL(it.pr?.url);
const jiraURL = it => safeURL(it.jira?.url);
const srcURL = (it, kind) => kind === "pr" ? ghURL(it) : jiraURL(it);
const embedOn = (it, kind) => S.embed && !summaryOnly && !!srcURL(it, kind);
const isAddable = it => S.groups.some(g => g.canAdd && g.ids.includes(it.id));
const detailOf = it => details.get(it.id);

/* The terminal button is a split button. The remembered mode is the main action, and the menu lists
   every way this item can open a terminal: in the page, in a new browser tab, or in a terminal on this machine. */
const TERM_MODES = ["page", "tab", "native"];
let termMode = "page";
try { const m = localStorage.getItem("taskboard.termMode"); if (TERM_MODES.includes(m)) termMode = m; } catch {}
const termModeIcon = { page: () => ICONS.browser, tab: () => ICONS.external, native: () => ICONS.term };
function termModes(c) { return TERM_MODES.filter(m => m === "native" ? c.native : c.web); }
function termButtons(c, page, tab, native) {
  const labels = { page, tab, native }, modes = termModes(c);
  if (!modes.length) return "";
  const mode = modes.includes(termMode) ? termMode : modes[0];
  const path = c.path ? ` data-path="${esc(c.path)}"` : "";
  const main = `<button type="button" class="btn primary" data-term-go data-mode="${mode}" data-tid="${esc(c.id)}"${path}${c.session ? " data-session" : ""}>${termModeIcon[mode]()}${esc(labels[mode])}</button>`;
  if (modes.length < 2) return main;
  const items = modes.map(m => `<button type="button" role="menuitemradio" tabindex="-1" aria-checked="${m === mode}" data-term-pick data-mode="${m}">${termModeIcon[m]()}${esc(labels[m])}</button>`).join("");
  return `<div class="split">${main}<button type="button" class="btn primary caret" data-term-menu aria-haspopup="menu" aria-expanded="false" aria-label="More terminal options" data-tip="More terminal options">${ICONS.chevron}</button><div class="menu" role="menu" aria-label="Terminal options">${items}</div></div>`;
}
function closeTermMenus(restoreFocus) {
  for (const m of $$(".split .menu.open")) {
    m.classList.remove("open");
    const caret = m.parentElement.querySelector("[data-term-menu]");
    caret?.setAttribute("aria-expanded", "false");
    if (restoreFocus && m.contains(document.activeElement)) caret?.focus();
  }
}
function openTermMenu(caret) {
  const menu = caret.parentElement.querySelector(".menu");
  closeTermMenus();
  menu.classList.add("open");
  caret.setAttribute("aria-expanded", "true");
  (menu.querySelector('[aria-checked="true"]') || menu.querySelector("button"))?.focus();
}
function runTerm(go, mode) {
  const id = go.dataset.tid, session = "session" in go.dataset;
  if (mode === "tab") return void window.open(`/term/${encodeURIComponent(id)}${session ? "" : "?start=1"}`, "term-" + id);
  if (mode === "native") return session ? attach(go) : startSession(go);
  if (session) return openTermTab();
  startInPage();
}

function actionsHTML(it) {
  const c = it.controls, id = esc(c.id), path = c.path ? ` data-path="${esc(c.path)}"` : "";
  const b = [];
  if (c.jira) b.push(`<button type="button" class="btn primary" data-create-jira="${id}">${ICONS.jira}${esc(c.jira)}</button>`);
  if (c.session) {
    b.push(termButtons(c, "Open in the browser", "Open in a new tab", "Open in a terminal"));
    if (c.stop) b.push(`<button type="button" class="btn danger" data-stop="${id}"${path}>${ICONS.stop}Stop session</button>`);
  } else if (c.start) {
    b.push(termButtons(c, c.start, c.start + " in a new tab", "Start terminal session"));
  }
  if (c.clone) b.push(`<button type="button" class="btn" data-clone-repo="${esc(c.repo)}">${ICONS.git}${esc(c.clone)}</button>`);
  if (isAddable(it)) b.push(`<button type="button" class="btn" data-add-repo="${esc(it.repo)}">${ICONS.plus}Add repo</button>`);
  if (c.clean) b.push(`<button type="button" class="btn danger" data-cleanup="${id}"${path} title="${esc(c.clean)}">${ICONS.trash}Clean up</button>`);
  const gh = ghURL(it), ji = jiraURL(it);
  b.push(gh ? ext(gh, `${ICONS.github}Open in GitHub`, "btn") : `<button type="button" class="btn" disabled>${ICONS.github}Open in GitHub</button>`);
  if (ji) b.push(ext(ji, `${ICONS.jira}Open in Jira`, "btn"));
  b.push(`<button type="button" class="btn icon" data-copy aria-label="Copy link" data-tip="Copy link">${ICONS.link}</button>`);
  if (S.canAct) b.push(`<button type="button" class="btn icon" data-highlight="${esc(it.id)}" aria-pressed="${hl.has(it.id)}" aria-label="${hl.has(it.id) ? "Remove highlight" : "Highlight"}" data-tip="${hl.has(it.id) ? "Remove highlight" : "Highlight"}">${ICONS.bookmark}</button>`);
  return b.join("");
}
/* The Terminal tab exists only while the item has a session, or a start from this page is under way. */
const termShown = it => it.controls.session || termStarted.has(it.id);
function tabsFor(it) {
  const tabs = [
    ["summary", "", "Summary", ""],
    ["pr", ICONS.github, "Pull request", it.pr ? `<span class="chip">#${it.pr.number}</span>` : ""],
    ["jira", ICONS.jira, "Jira", it.jira ? `<span class="chip">${esc(it.jira.key)}</span>` : ""],
    ["term", ICONS.term, "Terminal", it.session ? '<span class="dot text-ok" title="A session is running"></span>' : ""],
  ];
  return termShown(it) ? tabs : tabs.slice(0, -1);
}
function headHTML(it) {
  return `<div class="d-head">
    <button type="button" class="btn icon d-close" data-close aria-label="Close" data-tip="Close">${ICONS.close}</button>
    <div class="d-top">
      <div class="d-key"><button type="button" class="btn back" data-back>${ICONS.back}Back</button>${repoLabel(it)}${stageChip(it)}${it.stage === "CI failing" ? "" : ciChip(it)}${jiraBadge(it)}</div>
      <h2>${keyBox(it)}${esc(it.title)}</h2>
    </div>
    <div class="d-actions">${actionsHTML(it)}</div>
    <div class="tabs" role="tablist">${tabsFor(it).map(([k, ic, l, c]) => `<button type="button" class="tab" role="tab" id="tab-${k}" aria-controls="pane-${k}" data-t="${k}" aria-selected="${view.tab === k}" tabindex="${view.tab === k ? 0 : -1}">${ic}${l}${c}</button>`).join("")}</div>
  </div>`;
}

const note = (d, key, label) => {
  if (!S.canAct) return '<p class="none">Details from Jira and GitHub need a browser on the taskboard machine or a client certificate.</p>';
  if (!d) return `<p class="loading">Loading ${label}</p>`;
  if (d.status === "error") return `<p class="none">Could not load details: ${esc(d.error)}</p>`;
  if (d.status === "loading" && !d.data) return `<p class="loading">Loading ${label}</p>`;
  const err = d.data?.[key + "Error"];
  return err ? `<p class="none">Could not load ${label}: ${esc(err)}</p>` : "";
};

function paneSummary(it) {
  const out = [];
  const d = detailOf(it)?.data;
  if (it.kind === "task" && it.track?.length) {
    out.push(card(`Progress ${stageChip(it)}`, `<ol class="pipeline tone-${esc(it.tone)}" aria-label="Stage: ${esc(it.stage)}">${it.track.map(s => `<li class="${esc(s.state)}">${esc(s.label)}</li>`).join("")}</ol>`));
  }
  if (it.epic?.children?.length) {
    out.push(card(`Epic ${it.epic.open} open${it.epic.done ? `, ${it.epic.done} done` : ""}`, `<ul class="rows">${it.epic.children.map(c => `<li>
      ${c.onBoard && byId.has(c.key) ? `<button type="button" class="link mono" data-goto="${esc(c.key)}">${esc(c.key)}</button>` : ext(c.url, `<span class="mono">${esc(c.key)}</span>`, "", c.key)}
      <span class="grow">${esc(c.summary)}</span>
      ${c.onBoard ? `<span class="chip ${TONE[c.tone] ?? ""}">${esc(c.stage)}</span>` : `<span class="sub">${esc([c.status, c.assignee || "unassigned"].filter(Boolean).join(", "))}</span>`}</li>`).join("")}</ul>`));
  }
  if (it.plan) {
    const steps = d?.plan?.steps ?? [];
    const done = steps.filter(s => s.done).length;
    out.push(card(`Plan <span class="chip ${it.plan.approved ? "ok" : "warn"}">${it.plan.approved ? "Approved" : "Needs review"}</span>${steps.length ? `<span class="chip">${done} of ${steps.length} done</span>` : ""}`,
      `<p><a href="${esc(it.plan.url)}" target="plan-${esc(it.key)}" data-tab data-group="${esc(linkGroup)}">Open the plan</a>${it.plan.github ? ` · ${ext(it.plan.github, "Plan on GitHub")}` : ""}</p>${steps.map(s => `<label class="step${s.done ? " done" : ""}"><input type="checkbox" disabled ${s.done ? "checked" : ""}><span>${esc(s.text)}</span></label>`).join("")}`));
  }
  const rows = [
    it.repo && ["Repository", `<span class="mono">${ICONS.git}${esc(it.repo)}</span>`],
    it.pr && ["Pull request", `${prBadge(it)} ${ext(ghURL(it), "Open", "")}`],
    it.pr?.branch && ["Branch", `<span class="mono">${esc(it.pr.branch)}</span>`],
    it.jira && ["Jira", `${jiraBadge(it)}${it.jira.status ? ` <span class="none">${esc(it.jira.status)}</span>` : ""}${it.jira.missing ? ' <span class="none">not found</span>' : ""}`],
    it.parent && ["Epic", byId.has(it.parent.key)
      ? `<button type="button" class="link" data-goto="${esc(it.parent.key)}">${esc(it.parent.key)}</button> ${esc(it.parent.summary)}`
      : `${ext(it.parent.url, `<span class="mono">${esc(it.parent.key)}</span>`, "", it.parent.key)} ${esc(it.parent.summary)}`],
    it.author && ["Author", esc(it.author)],
    it.meta && !it.author && ["Note", esc(it.meta)],
    it.worktree && ["Worktree", `<span class="mono" title="${esc(it.worktree.path)}">${esc(it.worktree.dir)}</span>`],
    ["Session", it.session ? '<span class="chip ok">Running</span>' : '<span class="none">None</span>'],
    it.updated && ["Last activity", timeHTML(it.updated)],
  ];
  out.push(card("Details", kv(rows)));
  return out.join("");
}

function frameHTML(it, kind) {
  const u = srcURL(it, kind), name = kind === "pr" ? "GitHub" : "Jira", ic = kind === "pr" ? ICONS.github : ICONS.jira;
  return `<div class="frame-bar">${ic}<span class="mono frame-url">${esc(u)}</span>
    <a class="btn icon" href="${esc(u)}" target="_blank" rel="noopener noreferrer" aria-label="Open in new tab" data-tip="Open in new tab">${ICONS.link}</a>
    <button type="button" class="btn" data-embed-summary>Show summary</button></div>
    <div class="frame-note">${name} may refuse to load inside this view. If it stays blank, use Open in new tab.</div>
    <iframe src="${esc(u)}" title="${name} page for ${esc(it.title)}" loading="lazy" referrerpolicy="no-referrer" sandbox="allow-scripts allow-same-origin allow-forms allow-popups"></iframe>`;
}
const fullPageBtn = (it, kind) => S.embed && srcURL(it, kind)
  ? `<p><button type="button" class="btn" data-embed-page>Show full page</button></p>` : "";

function panePR(it) {
  const p = it.pr;
  if (!p) return card("No pull request", `<p class="none">${it.noTicket ? "" : "This task has no pull request yet. "}Start a session from the buttons above to begin work.</p>`);
  const dw = detailOf(it), d = dw?.data?.pr;
  const state = d?.state ? d.state.toLowerCase() : p.state;
  const draft = d ? d.draft : p.draft;
  const chips = [];
  if (state === "merged") chips.push('<span class="chip merged">Merged</span>');
  else if (state === "closed") chips.push('<span class="chip err">Closed</span>');
  else chips.push(draft ? '<span class="chip">Draft</span>' : '<span class="chip info">Open</span>');
  const review = d ? ({ APPROVED: "approved", CHANGES_REQUESTED: "changes" })[d.review] : p.review;
  if (review === "approved") chips.push('<span class="chip ok">Approved</span>');
  if (review === "changes") chips.push('<span class="chip warn">Changes requested</span>');
  chips.push(ciChip(it));
  let changes = null;
  if (d) {
    const tot = d.additions + d.deletions, a = tot ? Math.round(d.additions / tot * 5) : 0;
    changes = ["Changes", `${d.files} file${d.files === 1 ? "" : "s"} <span class="mono text-ok">+${d.additions}</span> <span class="mono text-err">−${d.deletions}</span><span class="diffstat">${Array.from({ length: 5 }, (_, i) => `<i class="${i < a ? "" : "d"}"></i>`).join("")}</span>`];
  }
  const status = note(dw, "pr", "pull request details");
  const checks = d?.checks?.length
    ? `<ul class="rows">${d.checks.map(c => `<li>${({ ok: ICONS.ok, fail: ICONS.x, run: ICONS.run, skip: ICONS.skip })[c.state] ?? ICONS.skip}<span class="grow mono">${ext(c.url, esc(c.name))}</span><span class="sub">${esc(c.detail ?? "")}</span></li>`).join("")}</ul>`
    : (d ? '<span class="none">No checks reported.</span>' : status || '<span class="none">No details.</span>');
  const RV = { approved: ["ok", "Approved"], changes: ["warn", "Changes requested"], commented: ["", "Commented"], dismissed: ["", "Dismissed"], pending: ["warn", "Pending"] };
  const reviewers = d?.reviewers?.length
    ? `<ul class="rows">${d.reviewers.map(r => `<li><span class="avatar">${esc(initials(r.name))}</span><span class="grow">${esc(r.name)}</span><span class="chip ${RV[r.state]?.[0] ?? ""}">${RV[r.state]?.[1] ?? esc(r.state)}</span></li>`).join("")}</ul>`
    : (d ? `<span class="none">No reviewers yet.${draft ? " Mark the pull request ready to request a review." : ""}</span>` : status || '<span class="none">No details.</span>');
  return fullPageBtn(it, "pr")
    + card(`${ICONS.github}#${p.number} ${esc(d?.title || it.title)}`, kv([
      ["Status", chips.join(" ")],
      ["Repository", `<span class="mono">${ICONS.git}${esc(p.repo)}</span>`],
      ["Branch", d?.branch || p.branch ? `<span class="mono">${esc(d?.branch || p.branch)}</span>` : ""],
      d?.base && ["Base", `<span class="mono">${esc(d.base)}</span>`],
      changes,
    ]) + (d ? "" : (status ? `<p class="mt-m">${status.replace(/^<p[^>]*>|<\/p>$/g, "")}</p>` : "")))
    + card("Checks", checks) + card("Reviewers", reviewers);
}

function paneJira(it) {
  const j = it.jira;
  if (!j) {
    return card(`${ICONS.jira}No Jira ticket linked`, `<p class="none">${it.noTicket ? "This pull request has no Jira ticket. Create one to track it. The ticket copies the pull request title and links back to it." : "No Jira ticket is linked to this item."}</p>`
      + (it.controls.jira ? `<p><button type="button" class="btn primary" data-create-jira="${esc(it.controls.id)}">${ICONS.jira}${esc(it.controls.jira)}</button></p>` : ""));
  }
  const dw = detailOf(it), d = dw?.data?.jira;
  const status = note(dw, "jira", "Jira details");
  const out = [fullPageBtn(it, "jira")];
  out.push(card(`${ICONS.jira}${ext(j.url, esc(j.key))}`, kv([
    ["Status", `<span class="chip ${d?.done ? "merged" : "info"}">${esc(d?.status || j.status || "Unknown")}</span>${j.missing ? ' <span class="none">not found</span>' : ""}`],
    d?.priority && ["Priority", esc(d.priority)],
    d?.assignee && ["Assignee", person(d.assignee)],
    d?.reporter && ["Reporter", person(d.reporter)],
    d?.labels?.length && ["Labels", d.labels.map(l => `<span class="chip">${esc(l)}</span>`).join("")],
    d?.updated && ["Updated", timeHTML(d.updated)],
  ]) + (d ? "" : (status ? `<p class="mt-m">${status.replace(/^<p[^>]*>|<\/p>$/g, "")}</p>` : ""))));
  if (d) {
    out.push(card("Description", d.description ? `<div class="text">${esc(d.description)}</div>` : '<span class="none">No description.</span>'));
    const done = d.subtasks?.filter(s => s.done).length ?? 0;
    out.push(card(`Subtasks ${d.subtasks?.length ? `<span class="chip">${done} of ${d.subtasks.length}</span>` : ""}`,
      d.subtasks?.length ? `<ul class="rows">${d.subtasks.map(s => `<li>${s.done ? ICONS.ok : ICONS.run}<span class="grow">${ext(j.url.replace(/[^/]*$/, "") + s.key, `<span class="mono">${esc(s.key)}</span>`)} ${esc(s.summary)}</span><span class="sub">${esc(s.status)}</span></li>`).join("")}</ul>` : '<span class="none">No subtasks.</span>'));
    out.push(card(`Comments ${d.commentsAll ? `<span class="chip">${d.commentsAll}</span>` : ""}`,
      d.comments?.length
        ? (d.commentsAll > d.comments.length ? `<p class="none">Showing the latest ${d.comments.length} of ${d.commentsAll}.</p>` : "")
          + d.comments.map(c => `<div class="comment"><span class="avatar">${esc(initials(c.author))}</span><div><span class="who">${esc(c.author || "Unknown")}</span><span class="t">${c.created ? timeHTML(c.created) : ""}</span><div class="text mt-xxxs">${esc(c.body)}</div></div></div>`).join("")
        : '<span class="none">No comments yet.</span>'));
  }
  return out.join("");
}

/* The terminal is the server's own terminal page in a frame. It is built once per item and kept across
   refreshes, because rebuilding it would drop the connection. */
function termWant(it) {
  const c = it.controls;
  if (!S.canAct) return { mode: "note", text: "The browser terminal needs a browser on the taskboard machine or a client certificate." };
  if (c.session || termStarted.has(it.id)) return { mode: "frame", key: c.id, src: `/term/${encodeURIComponent(c.id)}${c.session ? "" : "?start=1"}` };
  if (c.web && c.start) return { mode: "start", text: c.start };
  return { mode: "note", text: c.clone ? "Clone the repository first." : "There is no session, and none can start for this item." };
}
function syncTerm(it) {
  const pane = $('.pane[data-p="term"]');
  if (!pane) return;
  const want = termWant(it);
  if (want.mode === "frame" && !termOpened) return;
  if (pane.dataset.mode === want.mode && pane.dataset.key === (want.key ?? "")) return;
  pane.dataset.mode = want.mode;
  pane.dataset.key = want.key ?? "";
  if (want.mode === "frame") {
    pane.innerHTML = `<div class="term-bar">${ICONS.term}<span class="grow mono">${esc(want.key)}</span>
      <a class="btn icon" href="/term/${encodeURIComponent(want.key)}" target="term-${esc(want.key)}" data-tab data-group="${esc(linkGroup)}" data-tip="Open in its own tab" aria-label="Open in its own tab">${ICONS.external}</a></div>
      <iframe src="${esc(want.src)}" title="Terminal for ${esc(it.title)}"></iframe>`;
  } else if (want.mode === "start") {
    pane.innerHTML = `<div class="term-empty">${card("No session yet", `<p class="none">A session opens a worktree and a tmux window for this item, and starts the agent in it.</p><p><button type="button" class="btn primary" data-start-web>${ICONS.play}${esc(want.text)}</button></p>`)}</div>`;
  } else {
    pane.innerHTML = `<div class="term-empty">${card("No terminal", `<p class="none">${esc(want.text)}</p>`)}</div>`;
  }
}

function fillPanes(it) {
  const set = (name, html, framed) => {
    const p = $(`.pane[data-p="${name}"]`);
    p.classList.toggle("frame-pane", !!framed);
    p.innerHTML = html;
  };
  set("summary", paneSummary(it));
  set("pr", embedOn(it, "pr") ? frameHTML(it, "pr") : panePR(it), embedOn(it, "pr"));
  set("jira", embedOn(it, "jira") ? frameHTML(it, "jira") : paneJira(it), embedOn(it, "jira"));
  syncTerm(it);
}
function showTab() {
  const cur = byId.get(view.selected);
  if (cur && !termShown(cur)) {
    const pane = $('.pane[data-p="term"]');
    if (pane?.firstChild) {
      pane.textContent = "";
      pane.dataset.mode = pane.dataset.key = "";
    }
    if (view.tab === "term") {
      view.tab = "summary";
      writeHash();
    }
  }
  rememberTab();
  $$(".tab").forEach(b => {
    const on = b.dataset.t === view.tab;
    b.setAttribute("aria-selected", on);
    b.tabIndex = on ? 0 : -1;
  });
  $$(".pane").forEach(p => p.classList.toggle("on", p.dataset.p === view.tab));
  if (view.tab === "term") {
    termOpened = true;
    const it = byId.get(view.selected);
    if (it) syncTerm(it);
  }
}
const placeholder = '<div class="placeholder"><div><strong>Select an item</strong>Pick an item from the list to see its summary, pull request, Jira ticket and terminal.</div></div>';
let drawn = null;
function drawDetail() {
  const d = $("#detail");
  const it = byId.get(view.selected);
  if (!it) {
    d.innerHTML = placeholder;
    drawn = null;
    return;
  }
  linkGroup = it.controls.group || it.key || "";
  const focused = d.contains(document.activeElement) ? document.activeElement.id : "";
  if (drawn !== it.id) {
    d.innerHTML = `${headHTML(it)}<div class="panes">${["summary", "pr", "jira", "term"].map(k => `<div class="pane${k === "term" ? " term-pane" : ""}" data-p="${k}" id="pane-${k}" role="tabpanel" aria-labelledby="tab-${k}"></div>`).join("")}</div>`;
    drawn = it.id;
  } else {
    $(".d-head", d).outerHTML = headHTML(it);
  }
  fillPanes(it);
  showTab();
  if (focused) document.getElementById(focused)?.focus();
}

function loadDetail(id, force) {
  if (!S.canAct) return;
  const cur = details.get(id);
  if (!force && cur && (cur.status === "loading" || (cur.status === "ok" && Date.now() - cur.at < 60000))) return;
  details.set(id, { status: "loading", at: Date.now(), data: cur?.data });
  fetch("/detail?id=" + encodeURIComponent(id), { cache: "no-store" })
    .then(async r => {
      if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
      return r.json();
    })
    .then(data => details.set(id, { status: "ok", data, at: Date.now() }),
      err => details.set(id, { status: "error", error: String(err.message || err), at: Date.now() }))
    .finally(() => { if (view.selected === id) drawDetail(); });
  if (view.selected === id) drawDetail();
}

const syncDrawer = () => $("#scrim").classList.toggle("on", layout === "board" && $("#detail").classList.contains("open"));
function select(id) {
  if (!byId.has(id)) return;
  view.selected = id;
  view.tab = lastTab.get(id) ?? "summary";
  termOpened = false;
  drawItems();
  drawDetail();
  $("#detail").classList.add("open");
  syncDrawer();
  clearTimeout(detailTimer);
  detailTimer = setTimeout(() => loadDetail(id), 250);
  writeHash();
  if (layout === "board") $("[data-close]")?.focus({ preventScroll: true });
}
function closeDrawer() {
  const id = view.selected;
  $("#detail").classList.remove("open");
  if (layout === "board") {
    view.selected = null;
    drawn = null;
    drawItems();
    drawDetail();
    writeHash();
    if (id) $(`.kcard[data-id="${CSS.escape(id)}"]`)?.focus();
  }
  syncDrawer();
}

/* Actions. ask, post, route and the dialogs come from the shared action script. */
let toastTimer = 0;
function toast(msg) {
  const t = $("#toast");
  t.textContent = msg;
  t.classList.add("on");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.remove("on"), 3000);
}
function setBusy(button, busy) {
  button.classList.toggle("busy", busy);
  button.disabled = busy;
}
async function action(button, title, run) {
  setBusy(button, true);
  let r;
  try {
    r = await run();
  } finally {
    setBusy(button, false);
  }
  if (!r) return;
  if (!r.ok) return showError(title, typeof r.body === "string" ? r.body : "");
  toast(r.done);
  setTimeout(check, 300);
}
function addRepo(button) {
  const repo = button.dataset.addRepo;
  const same = $$("[data-add-repo]").filter(b => b.dataset.addRepo === repo);
  let added = false;
  for (const b of same) if (b !== button) setBusy(b, true);
  return action(button, "Could not add " + repo, async () => {
    const r = await post("/repos/add", { repo });
    if (r.ok) r.done = r.body.cloned ? "Cloned into " + r.body.path + " and added" : "Added " + r.body.path;
    added = r.ok;
    return r;
  }).finally(() => {
    for (const b of same) {
      if (b !== button) setBusy(b, false);
      if (added) b.disabled = true;
    }
  });
}
function createJira(button) {
  const id = button.dataset.createJira;
  return action(button, "Could not create a Jira ticket", async () => {
    const r = await post("/jira/create", { id });
    if (r.ok) r.done = "Created " + r.body.key;
    return r;
  });
}
function cloneRepo(button) {
  const repo = button.dataset.cloneRepo;
  return action(button, "Could not clone " + repo, async () => {
    const r = await post("/repos/clone", { repo });
    if (r.ok) r.done = r.body.cloned ? "Cloned into " + r.body.path : "Found " + r.body.path;
    return r;
  });
}
function startSession(button) {
  const key = button.dataset.tid;
  return action(button, "Could not start " + key, async () => {
    let r = await post(route(button, "start", key), { open: "terminal" });
    if (needsAnswer(r)) {
      const data = await askNewBranch(key, r.body);
      if (!data) return null;
      data.set("open", "terminal");
      r = await post(route(button, "start", key), data);
    }
    if (r.ok) r.done = r.body.opened ? "Started and opened" : "Started in " + r.body.target;
    return r;
  });
}
function stopSession(button) {
  const key = button.dataset.stop;
  return action(button, "Could not stop " + key, async () => {
    const yes = await ask("Stop the " + key + " session?", [
      el("p", { textContent: "This closes its tmux window and ends whatever is running there, such as the agent. The worktree is kept." }),
    ], "Stop session", true);
    if (!yes) return null;
    const r = await post(route(button, "stop", key));
    if (r.ok) {
      termStarted.delete(view.selected);
      termSeen.delete(view.selected);
    }
    r.done = "Stopped";
    return r;
  });
}
function cleanUp(button) {
  const key = button.dataset.cleanup;
  return action(button, "Could not clean up " + key, async () => {
    let r = await post(route(button, "cleanup", key));
    if (needsAnswer(r)) {
      const body = [];
      if (r.body.uncommitted?.length) body.push(
        el("p", { textContent: "Uncommitted changes. These will be lost:" }),
        el("pre", { textContent: r.body.uncommitted.join("\n") }));
      if (r.body.unpushed?.length) body.push(
        el("p", { textContent: "Commits not on any remote. These are kept on a branch, so they stay available:" }),
        el("pre", { textContent: r.body.unpushed.join("\n") }));
      if (!await ask("Remove the " + key + " worktree anyway?", body, "Remove anyway", true)) return null;
      r = await post(route(button, "cleanup", key), { force: "1" });
    }
    if (r.ok) r.done = r.body.kept ? "Cleaned up, kept branch " + r.body.kept : "Cleaned up";
    return r;
  });
}
async function attach(button) {
  let ok = false;
  try {
    ok = (await fetch(route(button, "attach", button.dataset.tid), { method: "POST", headers: { "X-Taskboard": "1" } })).ok;
  } catch {}
  toast(ok ? "Opened" : "Could not open the session");
}

async function toggleHighlight(id) {
  const on = !hl.has(id);
  setHighlights(on ? [...S.highlights, id] : S.highlights.filter(x => x !== id));
  const r = await post("/highlight", { id, on: on ? "1" : "0" });
  if (r.ok) {
    if (!pending) setHighlights(r.body.highlights);
    return;
  }
  setHighlights(on ? S.highlights.filter(x => x !== id) : [...S.highlights, id]);
  toast("Could not save the highlight");
}
function setHighlights(ids) {
  if (ids.slice().sort().join("\n") === S.highlights.slice().sort().join("\n")) return;
  S.highlights = ids;
  hl = new Set(ids);
  if (view.filter === "highlighted" && !validFilter("highlighted")) view.filter = "all";
  drawRail();
  drawItems();
  if (byId.has(view.selected)) drawDetail();
}

/* Updates */
let timer = 0;
async function refreshState() {
  const next = await (await fetch("/state", { cache: "no-store" })).json();
  const prev = sigs;
  S = next;
  refreshing = S.refreshing;
  index();
  for (const [id, at] of [...termStarted]) {
    const it = byId.get(id);
    if (it?.controls.session) termSeen.add(id);
    else if (!it || termSeen.has(id) || Date.now() - at > 30000) {
      termStarted.delete(id);
      termSeen.delete(id);
    }
  }
  sigs = new Map(S.items.map(i => [i.id, JSON.stringify(i)]));
  const gone = [...lastTab.keys()].filter(id => !byId.has(id));
  if (gone.length) {
    for (const id of gone) lastTab.delete(id);
    saveTabs();
  }
  if (!validFilter(view.filter)) view.filter = "all";
  const had = view.selected;
  if (had && !byId.has(had)) {
    view.selected = null;
    drawn = null;
    $("#detail").classList.remove("open");
    syncDrawer();
    toast(had + " is no longer on the board");
  }
  drawRail();
  drawStatus();
  drawErrors();
  drawItems();
  if (view.selected) {
    if (prev.get(view.selected) !== sigs.get(view.selected)) {
      details.delete(view.selected);
      drawDetail();
      loadDetail(view.selected);
    }
  } else if (had) {
    drawDetail();
  }
  writeHash();
}
async function check() {
  clearTimeout(timer);
  if (document.visibilityState === "visible") {
    try {
      const v = await (await fetch("/version", { cache: "no-store" })).json();
      if (v.version !== S.version) await refreshState();
      refreshing = v.refreshing;
      if (v.updated) S.updated = v.updated;
      drawStatus();
      if (!pending) setHighlights(v.highlights);
    } catch {}
  }
  timer = setTimeout(check, refreshing ? 5000 : 15000);
}
async function refreshNow(button) {
  setBusy(button, true);
  try {
    const res = await fetch("/refresh", { method: "POST", headers: { "X-Taskboard": "1" } });
    if (!res.ok) throw new Error(res.status);
    refreshing = true;
    drawStatus();
  } catch {
    toast("Refresh failed. Try again.");
  } finally {
    setBusy(button, false);
  }
  check();
}

/* Events */
function setLayout(l) {
  if (l === layout) return;
  layout = l;
  try { localStorage.setItem("taskboard.layout", l); } catch {}
  $("#app").dataset.layout = l;
  $("#detail").classList.remove("open");
  if (l === "board") {
    view.selected = null;
    drawn = null;
  }
  drawLayoutSeg();
  drawItems();
  drawDetail();
  syncDrawer();
  writeHash();
  $(`#layoutSeg${l === "board" ? "2" : ""} [data-lay="${l}"]`)?.focus();
}
function drawLayoutSeg() {
  const h = `<button type="button" data-lay="list" aria-pressed="${layout === "list"}" aria-label="List view" data-tip="List view">${ICONS.listV}</button><button type="button" data-lay="board" aria-pressed="${layout === "board"}" aria-label="Board view" data-tip="Board view">${ICONS.boardV}</button>`;
  $("#layoutSeg").innerHTML = h;
  $("#layoutSeg2").innerHTML = h;
}
function setFilter(f) {
  view.filter = validFilter(f) ? f : "all";
  drawRail();
  drawItems();
  writeHash();
  focusColumn();
}

document.addEventListener("click", e => {
  const t = e.target;
  if (!t.closest(".split")) closeTermMenus();
  const g = t.closest("#rail a[data-g]");
  if (g) { e.preventDefault(); return setFilter(g.dataset.g); }
  const mark = t.closest("[data-highlight]");
  if (mark) { e.stopPropagation(); return toggleHighlight(mark.dataset.highlight); }
  const lay = t.closest("[data-lay]");
  if (lay) return setLayout(lay.dataset.lay);
  if (t.closest("#refresh, #refresh2")) return refreshNow(t.closest("button"));
  const card = t.closest(".item, .kcard");
  if (card) return select(card.dataset.id);
  const tab = t.closest(".tab");
  if (tab) {
    view.tab = tab.dataset.t;
    showTab();
    return writeHash();
  }
  if (t.closest("[data-back]")) return $("#detail").classList.remove("open");
  if (t.closest("[data-close]")) return closeDrawer();
  const go = t.closest("[data-goto]");
  if (go) {
    view.filter = "all";
    view.query = "";
    $("#q").value = $("#q2").value = "";
    drawRail();
    select(go.dataset.goto);
    $(`.item[data-id="${CSS.escape(go.dataset.goto)}"]`)?.scrollIntoView({ block: "center" });
    return;
  }
  const caret = t.closest("[data-term-menu]");
  if (caret) {
    if (caret.getAttribute("aria-expanded") === "true") closeTermMenus(true);
    else openTermMenu(caret);
    return;
  }
  const pick = t.closest("[data-term-pick]");
  if (pick) {
    const go = pick.closest(".split").querySelector("[data-term-go]");
    termMode = pick.dataset.mode;
    try { localStorage.setItem("taskboard.termMode", termMode); } catch {}
    closeTermMenus(true);
    return runTerm(go, termMode);
  }
  const main = t.closest("[data-term-go]");
  if (main) return runTerm(main, main.dataset.mode);
  if (t.closest("[data-start-web]")) return startInPage();
  if (t.closest("[data-embed-summary]")) return setEmbed(true);
  if (t.closest("[data-embed-page]")) return setEmbed(false);
  if (t.closest("[data-copy]")) {
    const it = byId.get(view.selected);
    const u = it && (ghURL(it) || jiraURL(it));
    try { navigator.clipboard.writeText(u || "").catch(() => {}); } catch {}
    return toast(u ? "Link copied" : "Nothing to copy");
  }
  for (const [attr, fn] of [["stop", stopSession], ["cleanup", cleanUp], ["addRepo", addRepo],
    ["createJira", createJira], ["cloneRepo", cloneRepo]]) {
    const b = t.closest("button[data-" + attr.replace(/[A-Z]/g, c => "-" + c.toLowerCase()) + "]");
    if (b) return fn(b);
  }
});
function openTermTab() {
  view.tab = "term";
  showTab();
  writeHash();
}
function startInPage() {
  termStarted.set(view.selected, Date.now());
  const pane = $('.pane[data-p="term"]');
  if (pane) pane.dataset.mode = "";
  view.tab = "term";
  drawDetail();
  writeHash();
}
function setEmbed(summary) {
  summaryOnly = summary;
  try { summary ? localStorage.setItem("taskboard.embedSummary", "1") : localStorage.removeItem("taskboard.embedSummary"); } catch {}
  const it = byId.get(view.selected);
  if (it) drawDetail();
}
function moveFocus(items, from, key) {
  const i = items.indexOf(from);
  const next = key === "Home" ? 0 : key === "End" ? items.length - 1
    : (i + (key === "ArrowDown" || key === "ArrowRight" ? 1 : -1) + items.length) % items.length;
  items[next]?.focus();
  return items[next];
}
document.addEventListener("keydown", e => {
  if (e.key === "Escape") closeTermMenus(true);
  const menuKeys = ["ArrowDown", "ArrowUp", "Home", "End"];
  if (menuKeys.includes(e.key) && e.target.matches(".split .menu button")) {
    e.preventDefault();
    moveFocus($$("button", e.target.parentElement), e.target, e.key);
  }
  if (e.key === "ArrowDown" && e.target.matches("[data-term-menu]")) {
    e.preventDefault();
    openTermMenu(e.target);
  }
  if (e.key === "Tab" && e.target.matches(".split .menu button")) closeTermMenus();
  if (["ArrowLeft", "ArrowRight", "Home", "End"].includes(e.key) && e.target.matches(".tab")) {
    e.preventDefault();
    moveFocus($$(".tab", e.target.parentElement), e.target, e.key)?.click();
  }
  if (e.key === "Escape" && layout === "board" && $("#detail").classList.contains("open") && !dialog.open) return closeDrawer();
  if ((e.key === "Enter" || e.key === " ") && e.target.matches(".item, .kcard")) {
    e.preventDefault();
    select(e.target.dataset.id);
  }
});
for (const sel of ["#q", "#q2"]) {
  $(sel).addEventListener("input", e => {
    view.query = e.target.value;
    $(sel === "#q" ? "#q2" : "#q").value = view.query;
    drawItems();
  });
}
addEventListener("hashchange", () => {
  const h = readHash();
  if (h.g && h.g !== view.filter) setFilter(h.g);
});
document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") check(); });
setInterval(() => {
  for (const t of $$("time[data-ago]")) t.textContent = ago(t.dateTime);
}, 30000);

/* Start */
index();
sigs = new Map(S.items.map(i => [i.id, JSON.stringify(i)]));
$("#searchIcon").innerHTML = ICONS.search;
$("#searchIcon2").innerHTML = ICONS.search;
$("#app").dataset.layout = layout;
{
  const h = readHash();
  if (h.g && validFilter(h.g)) view.filter = h.g;
  if (h.i && byId.has(h.i)) {
    view.selected = h.i;
    view.tab = TABS.includes(h.t) ? h.t : lastTab.get(h.i) ?? "summary";
    if (layout === "list") $("#detail").classList.add("open");
  }
}
drawLayoutSeg();
drawRail();
drawStatus();
drawErrors();
drawItems();
drawDetail();
if (layout === "board" && view.selected) {
  $("#detail").classList.add("open");
  syncDrawer();
}
if (view.selected) loadDetail(view.selected);
taskboardExtension.onInstalled(state => {
  if (state !== "outdated") return;
  const link = $(".get-extension");
  if (link) {
    link.title = "Update the tab groups extension";
    link.setAttribute("aria-label", link.title);
  }
  // Once per version; if the extension still does not update, the link leads to the install page.
  if (taskboardExtension.supported && taskboardExtension.wrote() !== taskboardExtension.want) {
    taskboardExtension.update(false).catch(err => console.warn("taskboard extension update:", err));
  }
});
timer = setTimeout(check, refreshing ? 5000 : 15000);
})();
