// Tests for the home page statistics (day grid, colour steps, facts). Pure
// functions, no DOM:
//   docker run --rm -v "$PWD:/src" -w /src node:20-alpine node --test internal/webui/jstest/
import test from "node:test";
import assert from "node:assert/strict";
import { activityWeeks, activityFacts, level, LEVELS, topFolder, readingTime, num, WEEKS } from "../static/stats.js";

process.env.TZ = "Europe/Budapest";
const unix = (s) => new Date(s).getTime() / 1000;
const iso = (d) => [d.getFullYear(), d.getMonth() + 1, d.getDate()].join("-");

test("activityWeeks builds Monday-first weeks that end today", () => {
  const now = new Date("2026-12-02T15:00:00"); // a Wednesday
  const weeks = activityWeeks([], now);
  assert.equal(weeks.length, WEEKS);
  assert.ok(weeks.slice(0, -1).every((w) => w.length === 7));
  assert.ok(weeks.every((w) => w[0].date.getDay() === 1));
  assert.deepEqual(weeks.at(-1).map((d) => iso(d.date)), ["2026-11-30", "2026-12-1", "2026-12-2"]);
  assert.equal(iso(weeks[0][0].date), "2025-12-1");
  // Every calendar day once, also over the two clock changes.
  const days = weeks.flat().map((d) => iso(d.date));
  assert.equal(new Set(days).size, 52 * 7 + 3);
  // A Sunday closes a full week.
  assert.equal(activityWeeks([], new Date("2026-12-06T12:00:00")).at(-1).length, 7);
});

test("activityWeeks counts by the reader's calendar day", () => {
  const now = new Date("2026-12-02T01:00:00");
  const weeks = activityWeeks([
    unix("2026-12-01T23:30:00Z"), // already 2 December in Budapest
    unix("2026-12-01T22:59:00Z"),
    unix("2026-12-01T08:00:00Z"),
    unix("2020-01-01T08:00:00Z"), // outside the window
  ], now);
  assert.deepEqual(weeks.at(-1).map((d) => d.count), [0, 2, 1]);
  assert.equal(weeks.flat().reduce((n, d) => n + d.count, 0), 3);
});

test("level follows the legend", () => {
  assert.deepEqual([0, 1, 2, 3, 4, 6, 7, 500].map((n) => LEVELS[level(n)]), ["0", "1", "2-3", "2-3", "4-6", "4-6", "7+", "7+"]);
});

test("activityFacts finds the busiest day and the longest streak", () => {
  const day = (count, i) => ({ count, date: i });
  const facts = activityFacts([[0, 1, 2].map(day), [4, 4, 0, 1].map(day)]);
  assert.equal(facts.streak, 4, "a streak runs over the week end");
  assert.deepEqual(facts.busiest, { count: 4, date: 0 }, "the first of equal days");
  assert.deepEqual(activityFacts([[day(0, 0)]]), { busiest: null, streak: 0 });
});

test("topFolder counts top-level folders", () => {
  assert.deepEqual(topFolder(["INDEX.md", "b/x.md", "b/c/y.md", "a/x.md", "a/y.md"]), { count: 2, top: { name: "a", files: 2 } });
  assert.deepEqual(topFolder(["INDEX.md"]), { count: 0, top: null });
  assert.equal(topFolder(["__proto__/a.md"]).top.name, "__proto__");
});

test("readingTime is never zero", () => {
  assert.equal(readingTime(0), "1 min");
  assert.equal(readingTime(9000), "45 min");
  assert.equal(readingTime(12000), "1 h");
  assert.equal(readingTime(25000), "2 h 5 min");
});

test("numbers have no invisible characters in any locale", () => {
  assert.equal(num(1234567, "hu"), "1 234 567");
  assert.equal(num(1234567, "fr"), "1 234 567");
  assert.equal(num(1234567, "en"), "1,234,567");
});
