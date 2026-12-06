// Trove UI: the statistics on the home page. The numbers come from
// GET /v1/stats; the day grid is built here because only the browser knows
// the reader's time zone. The first half is pure (tested in jstest), the
// second half builds DOM nodes with the same helpers as the other views.

import { el, readHref } from "./render.js";

export const WEEKS = 53; // a full year
export const WEEKS_NARROW = 26; // shown when the chart has little room

const dayKey = (d) => d.getFullYear() + "-" + (d.getMonth() + 1) + "-" + d.getDate();

// activityWeeks turns commit times (Unix seconds) into weeks, Monday first,
// oldest first; the last week ends with today.
export function activityWeeks(times, now = new Date(), weeks = WEEKS) {
  const counts = new Map();
  for (const t of times || []) {
    const k = dayKey(new Date(t * 1000));
    counts.set(k, (counts.get(k) || 0) + 1);
  }
  const weekday = (now.getDay() + 6) % 7;
  const out = [];
  for (let w = 0; w < weeks; w++) {
    const week = [];
    for (let d = 0; d < 7; d++) {
      const back = (weeks - 1 - w) * 7 + weekday - d;
      if (back < 0) break;
      // Calendar arithmetic, so a 23 or 25 hour day shifts nothing.
      const date = new Date(now.getFullYear(), now.getMonth(), now.getDate() - back);
      week.push({ date, count: counts.get(dayKey(date)) || 0 });
    }
    out.push(week);
  }
  return out;
}

// level is the colour step of a day. The steps are fixed, so a day keeps
// its colour when a busier one appears.
export const LEVELS = ["0", "1", "2-3", "4-6", "7+"];
export function level(count) {
  return count <= 0 ? 0 : count === 1 ? 1 : count <= 3 ? 2 : count <= 6 ? 3 : 4;
}

// activityFacts finds the busiest day and the longest run of days with changes.
export function activityFacts(weeks) {
  let busiest = null;
  let run = 0;
  let streak = 0;
  for (const day of weeks.flat()) {
    run = day.count ? run + 1 : 0;
    streak = Math.max(streak, run);
    if (day.count && (!busiest || day.count > busiest.count)) busiest = day;
  }
  return { busiest, streak };
}

// topFolder is the top-level folder with the most files.
export function topFolder(paths) {
  const folders = new Map();
  for (const p of paths) {
    if (!p.includes("/")) continue;
    const name = p.slice(0, p.indexOf("/"));
    folders.set(name, (folders.get(name) || 0) + 1);
  }
  let top = null;
  for (const [name, files] of folders) {
    if (!top || files > top.files || (files === top.files && name < top.name)) top = { name, files };
  }
  return { count: folders.size, top };
}

// Many locales put a no-break space into numbers and dates ("12 345" in
// Hungarian). el() would mark it as an invisible character, so it becomes
// a normal space.
const plain = (s) => s.replace(/\s/g, " ");
export const num = (n, locale) => plain(n.toLocaleString(locale));
const fmtDate = (d, options) => plain(d.toLocaleDateString(undefined, options));

// readingTime assumes 200 words per minute.
export function readingTime(words) {
  const min = Math.max(1, Math.round(words / 200));
  const h = Math.floor(min / 60);
  return [h ? num(h) + " h" : "", min % 60 || !h ? (min % 60) + " min" : ""].filter(Boolean).join(" ");
}

export const plural = (n, word) => num(n) + " " + word + (n === 1 ? "" : "s");

// ---- DOM ----

const fmtDay = (d) => fmtDate(d, { year: "numeric", month: "short", day: "numeric" });
const sum = (weeks) => weeks.flat().reduce((n, d) => n + d.count, 0);

function tile(label, value, note) {
  const t = el("div", "stat");
  t.appendChild(el("dt", "stat-k", label));
  t.appendChild(el("dd", "stat-v", num(value)));
  t.appendChild(el("dd", "stat-note", note));
  return t;
}

function heatmap(weeks) {
  const box = el("div", "hm");
  box.setAttribute("aria-hidden", "true"); // the table below says the same
  const names = el("div", "hm-week hm-names");
  names.appendChild(el("span", "hm-month"));
  weeks[0].forEach((day, i) => {
    names.appendChild(el("span", "hm-name", i % 2 ? "" : fmtDate(day.date, { weekday: "short" })));
  });
  box.appendChild(names);
  const cells = new Map();
  weeks.forEach((week, i) => {
    const col = el("div", i < weeks.length - WEEKS_NARROW ? "hm-week hm-old" : "hm-week");
    // The month is written over the week that holds its first day.
    const first = week.find((d) => d.date.getDate() === 1);
    col.appendChild(el("span", "hm-month", first ? fmtDate(first.date, { month: "short" }) : ""));
    for (const day of week) {
      const cell = el("span", "hm-day hm-" + level(day.count));
      cells.set(cell, day);
      col.appendChild(cell);
    }
    box.appendChild(col);
  });
  return { box, cells };
}

function dayTable(weeks) {
  const days = weeks.flat().filter((d) => d.count).reverse();
  const det = el("details", "hm-table");
  det.appendChild(el("summary", null, "Show as a table"));
  const wrap = el("div", "hm-scroll");
  wrap.tabIndex = 0;
  wrap.setAttribute("role", "group");
  wrap.setAttribute("aria-label", "Changes per day");
  const table = el("table");
  const head = el("tr");
  for (const h of ["Day", "Changes"]) {
    const th = el("th", null, h);
    th.scope = "col";
    head.appendChild(th);
  }
  table.appendChild(head);
  for (const d of days) {
    const tr = el("tr");
    tr.appendChild(el("td", null, fmtDay(d.date)));
    tr.appendChild(el("td", null, num(d.count)));
    table.appendChild(tr);
  }
  wrap.appendChild(table);
  det.appendChild(wrap);
  return det;
}

function activity(weeks) {
  const box = el("div", "activity");
  const head = el("div", "activity-head");
  head.appendChild(el("h2", null, "Activity"));
  // Two captions: the narrow chart covers fewer weeks (see app.css).
  const caption = el("span", "muted");
  caption.appendChild(el("span", "hm-wide-only", plural(sum(weeks), "change") + " in the last 12 months"));
  caption.appendChild(el("span", "hm-narrow-only", plural(sum(weeks.slice(-WEEKS_NARROW)), "change") + " in the last 6 months"));
  const hovered = el("span", "activity-day");
  hovered.hidden = true;
  head.appendChild(caption);
  head.appendChild(hovered);
  box.appendChild(head);

  const { box: chart, cells } = heatmap(weeks);
  // Pointing at (or tapping) a day shows its value in place of the caption.
  chart.addEventListener("pointerover", (event) => {
    const day = cells.get(event.target);
    caption.hidden = !!day;
    hovered.hidden = !day;
    if (day) hovered.replaceChildren(el("strong", null, plural(day.count, "change")), el("span", "muted", fmtDay(day.date)));
  });
  chart.addEventListener("pointerleave", () => {
    caption.hidden = false;
    hovered.hidden = true;
  });
  box.appendChild(chart);

  const foot = el("div", "activity-foot");
  const legend = el("div", "hm-legend");
  legend.appendChild(el("span", null, "Changes per day"));
  LEVELS.forEach((label, i) => {
    const item = el("span", "hm-key");
    item.appendChild(el("span", "hm-day hm-" + i));
    item.appendChild(el("span", null, label));
    legend.appendChild(item);
  });
  foot.appendChild(legend);
  foot.appendChild(dayTable(weeks));
  box.appendChild(foot);
  return box;
}

// renderStats builds the whole block. chip is the label and value pill of
// the review page, paths are the files of the knowledge base.
export function renderStats(s, { paths, chip, now = new Date() }) {
  const box = document.createDocumentFragment();
  const folders = topFolder(paths);
  const tiles = el("dl", "stat-row");
  tiles.appendChild(tile("Files", s.files, folders.count ? "in " + plural(folders.count, "folder") : "no folders yet"));
  tiles.appendChild(tile("Words", s.words, readingTime(s.words) + " to read"));
  tiles.appendChild(tile("Characters", s.characters, "on " + plural(s.lines, "line")));
  tiles.appendChild(tile("Changes", s.changes, "since " + fmtDay(new Date(s.first))));
  box.appendChild(tiles);

  const weeks = activityWeeks(s.activity, now);
  box.appendChild(activity(weeks));

  const facts = activityFacts(weeks);
  const chips = el("div", "chips");
  if (s.longest) {
    const a = el("a", "chip-v", s.longest.path);
    a.href = readHref(s.longest.path);
    const v = el("span");
    v.appendChild(a);
    v.appendChild(el("span", "muted", " (" + plural(s.longest.words, "word") + ")"));
    chips.appendChild(chip("longest file", v));
  }
  if (folders.top) chips.appendChild(chip("biggest folder", folders.top.name + " (" + plural(folders.top.files, "file") + ")"));
  if (facts.busiest) chips.appendChild(chip("busiest day", fmtDay(facts.busiest.date) + " (" + plural(facts.busiest.count, "change") + ")"));
  if (facts.streak > 1) chips.appendChild(chip("longest streak", plural(facts.streak, "day")));
  if (s.top_agent) chips.appendChild(chip("top agent", s.top_agent.name + " (" + plural(s.top_agent.changes, "change") + ")"));
  box.appendChild(chips);
  return box;
}
