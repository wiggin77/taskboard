"use strict";
// Shared by every page that shows the left menu: icons, escaping and the menu itself.

const esc = s => String(s ?? "").replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
const safeURL = u => /^https?:\/\//i.test(u ?? "") ? u : "";

const svg = (p, s = 14, extra = "") =>
  `<svg width="${s}" height="${s}" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" ${extra}>${p}</svg>`;

const ICONS = {
  logo: '<svg width="28" height="28" viewBox="0 0 32 32" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><circle cx="16" cy="16" r="12"/><path d="m21 11-3 7-7 3 3-7z" fill="currentColor" stroke="none"/></svg>',
  git: '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="6" cy="6" r="2.5"/><circle cx="6" cy="18" r="2.5"/><circle cx="18" cy="8" r="2.5"/><path d="M6 8.5v7M18 10.5c0 4-6 3-11 6"/></svg>',
  github: '<svg width="14" height="14" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M12 .297c-6.63 0-12 5.373-12 12 0 5.303 3.438 9.8 8.205 11.385.6.113.82-.258.82-.577 0-.285-.01-1.04-.015-2.04-3.338.724-4.042-1.61-4.042-1.61C4.422 18.07 3.633 17.7 3.633 17.7c-1.087-.744.084-.729.084-.729 1.205.084 1.838 1.236 1.838 1.236 1.07 1.835 2.809 1.305 3.495.998.108-.776.417-1.305.76-1.605-2.665-.3-5.466-1.332-5.466-5.93 0-1.31.465-2.38 1.235-3.22-.135-.303-.54-1.523.105-3.176 0 0 1.005-.322 3.3 1.23.96-.267 1.98-.399 3-.405 1.02.006 2.04.138 3 .405 2.28-1.552 3.285-1.23 3.285-1.23.645 1.653.24 2.873.12 3.176.765.84 1.23 1.91 1.23 3.22 0 4.61-2.805 5.625-5.475 5.92.42.36.81 1.096.81 2.22 0 1.606-.015 2.896-.015 3.286 0 .315.21.69.825.57C20.565 22.092 24 17.592 24 12.297c0-6.627-5.373-12-12-12"/></svg>',
  jira: '<svg class="jira-ic" width="14" height="14" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M11.571 11.513H0a5.218 5.218 0 0 0 5.232 5.215h2.13v2.057A5.215 5.215 0 0 0 12.575 24V12.518a1.005 1.005 0 0 0-1.005-1.005zm5.723-5.756H5.736a5.215 5.215 0 0 0 5.215 5.214h2.129v2.058a5.218 5.218 0 0 0 5.215 5.214V6.758a1.001 1.001 0 0 0-1.001-1.001zM23.013 0H11.455a5.215 5.215 0 0 0 5.215 5.215h2.129v2.057A5.215 5.215 0 0 0 24 12.483V1.005A1.001 1.001 0 0 0 23.013 0Z"/></svg>',
  link: svg('<path d="M10 13a5 5 0 0 0 7.07 0l3-3a5 5 0 0 0-7.07-7.07l-1.5 1.5M14 11a5 5 0 0 0-7.07 0l-3 3a5 5 0 0 0 7.07 7.07l1.5-1.5"/>'),
  term: svg('<path d="m4 17 6-6-6-6M12 19h8"/>'),
  back: svg('<path d="m15 18-6-6 6-6"/>'),
  close: svg('<path d="M6 6l12 12M18 6 6 18"/>', 16),
  ok: svg('<path d="m5 12.5 4.5 4.5L19 7"/>', 16, 'style="color:var(--ok)"'),
  x: svg('<path d="M6 6l12 12M18 6 6 18"/>', 16, 'style="color:var(--err)"'),
  run: svg('<path d="M12 3a9 9 0 1 0 9 9"/>', 16, 'style="color:var(--warn)"'),
  skip: svg('<circle cx="12" cy="12" r="8"/><path d="M8 12h8"/>', 16, 'style="color:var(--text-2)"'),
  spin: svg('<path d="M21 12a9 9 0 1 1-6.219-8.56"/>'),
  refresh: svg('<path d="M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8"/><path d="M21 3v5h-5"/><path d="M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16"/><path d="M8 16H3v5"/>', 16),
  play: svg('<polygon points="6 3 20 12 6 21 6 3"/>'),
  stop: svg('<circle cx="12" cy="12" r="10"/><rect x="9" y="9" width="6" height="6" rx="1"/>'),
  trash: svg('<path d="M3 6h18"/><path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/><path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/><path d="M10 11v6M14 11v6"/>'),
  undo: svg('<path d="M9 14 4 9l5-5"/><path d="M4 9h10.5a5.5 5.5 0 0 1 0 11H11"/>'),
  chevron: svg('<path d="m6 9 6 6 6-6"/>', 14),
  plus: svg('<path d="M12 5v14M5 12h14"/>'),
  browser: svg('<rect x="2" y="4" width="20" height="16" rx="2"/><path d="M2 8h20"/><path d="M6 4v4"/><path d="M10 4v4"/>'),
  external: svg('<path d="M15 3h6v6M10 14 21 3M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>'),
  bookmark: svg('<path d="m19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z"/>', 16),
  search: svg('<circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/>', 16),
  listV: svg('<path d="M8 6h13M8 12h13M8 18h13"/><circle cx="3.5" cy="6" r="1"/><circle cx="3.5" cy="12" r="1"/><circle cx="3.5" cy="18" r="1"/>', 16),
  boardV: svg('<rect x="3" y="3" width="5" height="18" rx="1"/><rect x="10" y="3" width="5" height="12" rx="1"/><rect x="17" y="3" width="4" height="8" rx="1"/>', 16),
  sync: svg('<path d="M21 12a9 9 0 1 1-3-6.7L21 8M21 3v5h-5"/>'),
  sunS: svg('<circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/>'),
  moonS: svg('<path d="M21 13a8 8 0 1 1-9.99-9.99A6.5 6.5 0 0 0 21 13z"/>'),
  autoS: svg('<circle cx="12" cy="12" r="9"/><path d="M12 3a9 9 0 0 1 0 18z" fill="currentColor"/>'),
  server: svg('<rect x="2" y="3" width="20" height="8" rx="2"/><rect x="2" y="13" width="20" height="8" rx="2"/><path d="M6 7h.01M6 17h.01"/>'),
};

const RAIL_ICONS = {
  all: svg('<path d="M8 6h13M8 12h13M8 18h13"/><circle cx="3.5" cy="6" r="1"/><circle cx="3.5" cy="12" r="1"/><circle cx="3.5" cy="18" r="1"/>', 22),
  highlighted: svg('<path d="m19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z"/>', 22),
  "needs-you": svg('<circle cx="12" cy="12" r="9"/><path d="M12 7v6M12 16.5v.5"/>', 22),
  reviews: svg('<path d="M2 12s4-7 10-7 10 7 10 7-4 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/>', 22),
  "waiting-on-others": svg('<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>', 22),
  "in-progress": svg('<circle cx="12" cy="12" r="9"/><path d="m10 8 6 4-6 4z" fill="currentColor"/>', 22),
  "needs-clean-up": svg('<path d="M3 6h18"/><path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/><path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/>', 22),
  epics: svg('<path d="m12 3 9 5-9 5-9-5z"/><path d="m3 13 9 5 9-5"/>', 22),
  "not-started": svg('<circle cx="12" cy="12" r="9" stroke-dasharray="3 3"/>', 22),
  "other-repos": svg('<circle cx="6" cy="6" r="2.5"/><circle cx="6" cy="18" r="2.5"/><circle cx="18" cy="8" r="2.5"/><path d="M6 8.5v7M18 10.5c0 4-6 3-11 6"/>', 22),
  done: svg('<circle cx="12" cy="12" r="9"/><path d="m8 12.5 3 3 5-6"/>', 22),
  settings: svg('<path d="M12.22 2h-.44a2 2 0 0 0-2 2v.18a2 2 0 0 1-1 1.73l-.43.25a2 2 0 0 1-2 0l-.15-.08a2 2 0 0 0-2.73.73l-.22.38a2 2 0 0 0 .73 2.73l.15.1a2 2 0 0 1 1 1.72v.51a2 2 0 0 1-1 1.74l-.15.09a2 2 0 0 0-.73 2.73l.22.38a2 2 0 0 0 2.73.73l.15-.08a2 2 0 0 1 2 0l.43.25a2 2 0 0 1 1 1.73V20a2 2 0 0 0 2 2h.44a2 2 0 0 0 2-2v-.18a2 2 0 0 1 1-1.73l.43-.25a2 2 0 0 1 2 0l.15.08a2 2 0 0 0 2.73-.73l.22-.39a2 2 0 0 0-.73-2.73l-.15-.08a2 2 0 0 1-1-1.74v-.5a2 2 0 0 1 1-1.74l.15-.09a2 2 0 0 0 .73-2.73l-.22-.38a2 2 0 0 0-2.73-.73l-.15.08a2 2 0 0 1-2 0l-.43-.25a2 2 0 0 1-1-1.73V4a2 2 0 0 0-2-2z"/><circle cx="12" cy="12" r="3"/>', 22),
  puzzle: svg('<path d="M15.39 4.39a1 1 0 0 0 1.68-.474 2.5 2.5 0 1 1 3.014 3.015 1 1 0 0 0-.474 1.68l1.683 1.682a2.414 2.414 0 0 1 0 3.414L19.61 15.39a1 1 0 0 1-1.68-.474 2.5 2.5 0 1 0-3.014 3.015 1 1 0 0 1 .474 1.68l-1.683 1.682a2.414 2.414 0 0 1-3.414 0L8.61 19.61a1 1 0 0 0-1.68.474 2.5 2.5 0 1 1-3.014-3.015 1 1 0 0 0 .474-1.68l-1.683-1.682a2.414 2.414 0 0 1 0-3.414L4.39 8.61a1 1 0 0 1 1.68.474 2.5 2.5 0 1 0 3.014-3.015 1 1 0 0 1-.474-1.68l1.683-1.682a2.414 2.414 0 0 1 3.414 0z"/>', 22),
  expand: svg('<path d="m13 17 5-5-5-5M6 17l5-5-5-5"/>', 22),
  collapse: svg('<path d="m11 17-5-5 5-5M18 17l-5-5 5-5"/>', 22),
};
const THEME_ICON = `<span class="theme-ic">${svg('<circle cx="12" cy="12" r="9"/><path d="M12 3a9 9 0 0 1 0 18z" fill="currentColor"/>', 22, 'class="t-auto"')}${svg('<circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/>', 22, 'class="t-light"')}${svg('<path d="M21 13a8 8 0 1 1-9.99-9.99A6.5 6.5 0 0 0 21 13z"/>', 22, 'class="t-dark"')}</span>`;

// Groups with a tone of "needs" get an alert badge; All and Done show no count.
function renderRail(nav, { groups, highlighted, active, settings }) {
  const wide = document.documentElement.dataset.rail === "wide";
  const entry = (id, label, count, alert) => {
    const badge = count && id !== "all" && id !== "done" ? `<span class="count${alert ? " alert" : ""}">${count}</span>` : "";
    return `<a class="nav" href="/#g=${esc(id)}" data-g="${esc(id)}" ${active === id ? 'aria-current="page"' : ""} aria-label="${esc(label)}">${RAIL_ICONS[id] ?? RAIL_ICONS.all}<span class="lbl">${esc(label)}</span>${badge}<span class="tip">${esc(label)}</span></a>`;
  };
  nav.innerHTML = `
    <div class="head"><div class="logo">${ICONS.logo}</div><span class="name">taskboard</span></div>
    <button type="button" class="nav" id="railToggle" aria-label="${wide ? "Collapse menu" : "Expand menu"}">${wide ? RAIL_ICONS.collapse : RAIL_ICONS.expand}<span class="lbl">Collapse</span><span class="tip">Expand menu</span></button>
    <div class="sep"></div>
    ${entry("all", "All", 0)}
    ${groups.map(g => entry(g.id, g.name, g.count, g.tone === "needs")).join("")}
    ${highlighted ? entry("highlighted", "Highlighted", highlighted) : ""}
    <div class="grow"></div><div class="sep"></div>
    <a class="nav get-extension" href="/extension" aria-label="Get the tab groups extension" title="Get the tab groups extension">${RAIL_ICONS.puzzle}<span class="lbl">Tab groups extension</span><span class="tip">Tab groups extension</span></a>
    ${settings ? `<a class="nav" href="/settings" ${active === "settings" ? 'aria-current="page"' : ""} aria-label="Settings">${RAIL_ICONS.settings}<span class="lbl">Settings</span><span class="tip">Settings</span></a>` : ""}
    <button type="button" class="nav theme" title="Theme" aria-label="Change theme">${THEME_ICON}<span class="lbl" data-theme-label></span><span class="tip" data-theme-label></span></button>`;
  nav.querySelector("#railToggle").onclick = () => {
    const next = !(document.documentElement.dataset.rail === "wide");
    if (next) document.documentElement.dataset.rail = "wide";
    else delete document.documentElement.dataset.rail;
    try { next ? localStorage.setItem("taskboard.rail", "wide") : localStorage.removeItem("taskboard.rail"); } catch {}
    renderRail(nav, { groups, highlighted, active, settings });
    nav.querySelector("#railToggle").focus();
  };
  window.taskboardTheme?.refresh();
}
