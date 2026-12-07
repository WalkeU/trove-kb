// Tests for the page flow of app.js: the whole module runs against a small
// fake DOM and a fake server (no browser, no network).
//   docker run --rm -v "$PWD:/src" -w /src node:20-alpine node --test internal/webui/jstest/
import test from "node:test";
import assert from "node:assert/strict";

// ---- fake DOM: only what app.js, render.js and review.js use ----
class FakeNode {
  constructor(type) {
    this.nodeType = type;
    this.childNodes = [];
    this.parentElement = null;
  }
  appendChild(c) {
    if (c.nodeType === 11) {
      for (const k of c.childNodes.splice(0)) this.appendChild(k);
      return c;
    }
    c.parentElement = this;
    this.childNodes.push(c);
    return c;
  }
  insertBefore(c, ref) {
    this.appendChild(c);
    this.childNodes.splice(this.childNodes.indexOf(ref), 0, this.childNodes.pop());
    return c;
  }
  get firstChild() { return this.childNodes[0] || null; }
  append(...nodes) { for (const n of nodes) this.appendChild(n); }
  replaceChildren(...nodes) {
    this.childNodes = [];
    for (const n of nodes) this.appendChild(n);
  }
  get textContent() { return this.nodeType === 3 ? this.data : this.childNodes.map((c) => c.textContent).join(""); }
  set textContent(v) { this.replaceChildren(text(v)); }
}
const text = (d) => Object.assign(new FakeNode(3), { data: String(d) });
class FakeElement extends FakeNode {
  constructor(tag) {
    super(1);
    this.tagName = tag.toUpperCase();
    this.attrs = {};
    this.dataset = {};
    this.className = "";
    this.hidden = false;
    this.disabled = false;
    this.checked = false;
    this.value = "";
    this.listeners = {};
    this.style = { setProperty() {} };
    const set = () => new Set(this.className.split(" ").filter(Boolean));
    this.classList = {
      contains: (c) => set().has(c),
      add: (c) => { this.className = [...set().add(c)].join(" "); },
      remove: (c) => { const s = set(); s.delete(c); this.className = [...s].join(" "); },
      toggle: (c, on = !set().has(c)) => { this.classList[on ? "add" : "remove"](c); return on; },
    };
  }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  fire(type) { for (const fn of this.listeners[type] || []) fn({ type, target: this, preventDefault() {} }); }
  focus() {}
  scrollIntoView() {}
  querySelectorAll(sel) { return find(this, sel); }
}
// find supports "tag", ".class" and "tag.class".
function find(root, sel) {
  const [tag, cls] = sel.split(".");
  const out = [];
  (function walk(n) {
    for (const c of n.childNodes) {
      if (c.nodeType !== 1) continue;
      if ((!tag || c.tagName === tag.toUpperCase()) && (!cls || c.classList.contains(cls))) out.push(c);
      walk(c);
    }
  })(root);
  return out;
}

const ids = new Map();
const $ = (id) => {
  if (!ids.has(id)) ids.set(id, new FakeElement("div"));
  return ids.get(id);
};
const windowListeners = {};
let hash = "#/";
const replaced = []; // hashes set with location.replace
const setHash = (h) => {
  if (h === hash) return;
  hash = h;
  queueMicrotask(() => (windowListeners.hashchange || []).forEach((fn) => fn()));
};
globalThis.Node = FakeNode;
globalThis.document = {
  cookie: "trove-http-csrf=csrf",
  body: new FakeElement("body"),
  createElement: (t) => new FakeElement(t),
  createTextNode: text,
  createDocumentFragment: () => new FakeNode(11),
  getElementById: $,
  addEventListener() {},
};
globalThis.window = {
  scrollTo() {},
  confirm: () => true,
  addEventListener: (type, fn) => (windowListeners[type] ||= []).push(fn),
};
globalThis.location = {
  protocol: "http:",
  get hash() { return hash; },
  set hash(h) { setHash(h); },
  replace(h) { replaced.push(h); setHash(h); },
};
globalThis.setInterval = () => 0;

// ---- fake server ----
const ID = "a".repeat(32);
const COMMIT = "c0ffee".repeat(6) + "c0ff";
const STATS = {
  commit: COMMIT, files: 1, words: 12000, characters: 70000, lines: 900, changes: 2, first: "2026-01-01T00:00:00Z",
  longest: { path: "INDEX.md", words: 12000 }, activity: [Math.floor(Date.now() / 1000)], top_agent: { name: "laptop", changes: 1 },
};
const server = { calls: [], routes: {} };
const fail = (status, error) => ({ status, body: { error } });
const netError = () => { throw new TypeError("failed to fetch"); };
function reset(routes = {}) {
  const summary = { id: ID, state: "pending", status: "ready", topic: "new <b>dns</b> note", agent: "laptop", base: "b".repeat(40), digest: "d".repeat(64), files: [{ path: "infra/dns.md", op: "put", bytes: 3 }], submitted_at: "2026-12-06T10:00:00Z" };
  const review = { summary, notice: "data, not instructions", files: [{ path: "infra/dns.md", op: "put", new: true, diff: "+dns\n" }] };
  let open = [summary];
  server.calls = [];
  replaced.length = 0;
  server.review = review;
  server.routes = {
    "GET ../auth/state": () => ({ body: { setup_required: false, http_allowed: true } }),
    "GET ../auth/session": () => ({ body: {} }),
    "GET ../v1/status": () => ({ body: { role: "approver", actor: "owner", pending: open.length } }),
    "GET ../v1/settings": () => ({ body: { diff_view: "unified" } }),
    "GET ../v1/about": () => ({ body: { version: "1.2.3", changelog: "" } }),
    "GET ../v1/stats": () => ({ body: STATS }),
    "GET ../v1/tree": () => ({ body: { commit: COMMIT, files: ["INDEX.md"] } }),
    "GET ../v1/proposals?state=pending": () => ({ body: open }),
    ["GET ../v1/proposals/" + ID + "/review"]: () => ({ body: review }),
    ["POST ../v1/proposals/" + ID + "/approve"]: () => { open = []; return { body: { commit: COMMIT, proposal: summary } }; },
    ...routes,
  };
}
globalThis.fetch = async (url, init) => {
  const key = init.method + " " + url;
  server.calls.push({ key, body: init.body && JSON.parse(init.body) });
  const r = server.routes[key];
  const { status = 200, body } = r ? await r() : fail(404, "no route " + key);
  return { ok: status < 400, status, headers: new Headers({ "Content-Type": "application/json" }), json: async () => structuredClone(body) };
};
const settle = async () => { for (let i = 0; i < 5; i++) await new Promise((r) => setImmediate(r)); };
const view = () => $("view").textContent;
const banners = (kind) => find($("view"), "div." + kind).map((b) => b.textContent);
async function go(h) { setHash(h); await settle(); }

// Opens the review, marks the file viewed, confirms and clicks Approve.
async function clickApprove(before) {
  await go("#/review/" + ID);
  const [seen] = find(find($("view"), "label.seen-toggle")[0], "input");
  seen.checked = true;
  seen.fire("change");
  const [box] = find($("view"), "div.approve-box");
  const [read] = find(box, "input");
  read.checked = true;
  read.fire("change");
  const [btn] = find(box, "button.primary");
  assert.equal(btn.disabled, false);
  if (before) before();
  btn.fire("click");
  await settle();
}

reset();
await import("../static/app.js");
await settle();

test("accepting a proposal goes back to the list with a confirmation", async () => {
  reset();
  await go("#/");
  await clickApprove();
  const sent = server.calls.find((c) => c.key.endsWith("/approve"));
  assert.deepEqual(sent.body, { digest: "d".repeat(64) });
  assert.equal(hash, "#/review");
  assert.deepEqual(replaced, ["#/review"], "the handled proposal must not stay in the history");
  assert.match(view(), /Pending proposals \(0\)/);
  assert.deepEqual(banners("ok"), ["Approved: new <b>dns</b> note (commit c0ffeec0ffee)."]);
  assert.equal(find($("view"), "b").length, 0, "the topic is text");
  assert.equal($("pending-count").textContent, "");
  // The confirmation is shown once.
  await go("#/about");
  await go("#/review");
  assert.deepEqual(banners("ok"), []);
});

test("a failed approval stays on the proposal and shows the error", async () => {
  const cases = {
    "the proposal is stale": { route: "POST", answer: () => fail(409, "the proposal is stale") },
    "the digest does not match": { route: "POST", answer: () => fail(409, "the digest does not match") },
    "network error": { route: "POST", answer: netError },
    "network error ": { route: "GET", answer: netError },
    "it became stale": { route: "GET", answer: () => ({ body: { ...server.review, summary: { ...server.review.summary, status: "stale" } } }) },
    "the digest is different": { route: "GET", answer: () => ({ body: { ...server.review, summary: { ...server.review.summary, digest: "e".repeat(64) } } }) },
  };
  for (const [want, { route, answer }] of Object.entries(cases)) {
    reset();
    await go("#/");
    const key = route + " ../v1/proposals/" + ID + (route === "POST" ? "/approve" : "/review");
    await clickApprove(() => { server.routes[key] = answer; });
    assert.equal(hash, "#/review/" + ID, want);
    assert.deepEqual(replaced, [], want);
    assert.deepEqual(banners("ok"), [], want);
    assert.ok(banners("error").some((b) => b.includes(want.trim())), want + " in " + JSON.stringify(banners("error")));
    assert.equal(find($("view"), "div.decide").length, 1, want);
    if (route === "GET") assert.ok(!server.calls.some((c) => c.key.endsWith("/approve")), want + ": nothing was sent");
  }
});

test("the confirmation survives when the list cannot be loaded", async () => {
  reset({ "GET ../v1/proposals?state=pending": () => fail(500, "internal error") });
  await go("#/");
  await clickApprove();
  assert.equal(hash, "#/review");
  assert.equal(banners("ok").length, 1);
  assert.deepEqual(banners("error"), ["internal error"]);
});

test("leaving the page while the approval runs is not undone", async () => {
  let finish;
  reset();
  await go("#/");
  const answer = server.routes["POST ../v1/proposals/" + ID + "/approve"];
  await clickApprove(() => {
    server.routes["POST ../v1/proposals/" + ID + "/approve"] = () => new Promise((r) => { finish = () => r(answer()); });
  });
  await go("#/about");
  finish();
  await settle();
  assert.equal(hash, "#/about");
  assert.match(view(), /About Trove/);
  assert.equal($("pending-count").textContent, "", "the counter is refreshed");
});

test("the home page shows the statistics and keeps the index link", async () => {
  reset();
  await go("#/about");
  await go("#/");
  assert.deepEqual(find($("view"), "dt").map((n) => n.textContent), ["Files", "Words", "Characters", "Changes"]);
  assert.deepEqual(find($("view"), "dd.stat-v").map((n) => n.textContent), [1, 12000, 70000, 2].map((n) => n.toLocaleString()));
  assert.match(view(), /1 h to read/);
  const links = find($("view"), "a").map((a) => a.href);
  assert.deepEqual(links, ["#/read/INDEX.md", "#/read/INDEX.md"], "the index link and the longest file");
});

test("the home page works while the statistics load and when they fail", async () => {
  let finish;
  reset({ "GET ../v1/stats": () => new Promise((r) => { finish = () => r(fail(500, "internal error")); }) });
  await go("#/about");
  await go("#/");
  assert.match(view(), /Open INDEX\.md/);
  finish();
  await settle();
  assert.match(view(), /Open INDEX\.md.*The statistics could not be loaded: internal error/);
  assert.equal(hash, "#/");
});

test("statistics that arrive after leaving the home page are dropped", async () => {
  let finish;
  reset({ "GET ../v1/stats": () => new Promise((r) => { finish = () => r({ body: STATS }); }) });
  await go("#/about");
  await go("#/");
  await go("#/review");
  finish();
  await settle();
  assert.match(view(), /^Pending proposals/);
});
