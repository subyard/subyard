// SPDX-License-Identifier: Apache-2.0
// Project groups for the spaces sidebar: reads the groups file (docs/groups-file.md) and puts
// the shipped sidebar's rows in group order. No imports, so Herdr and Node run the same code.

export const SCHEMA = 1;
// Relative to the home folder of the machine that owns the spaces.
export const FILE = ".config/herdr-grouped-spaces/groups.json";
// The group id pattern docs/groups.schema.json states; a test keeps them equal.
export const ID = /^[A-Za-z0-9._-]{1,64}$/;
const TITLE = 80;
const HEX = /^#[0-9A-Fa-f]{6}$/;
// Herdr's theme color names (herdr.d.ts, theme()).
export const THEME_COLORS = Object.freeze([
  "background", "surface", "canvas", "chrome", "popover", "raised", "hover", "selected", "border", "input",
  "foreground", "muted", "dim", "accent", "accent_foreground", "solid", "solid_foreground", "selection",
  "working", "blocked", "done", "idle", "unknown",
  ...Array.from({ length: 16 }, (_, i) => `ansi${i}`),
]);
const knownColor = (v) => (typeof v === "string" && (HEX.test(v) || THEME_COLORS.includes(v)) ? v : null);
// Control characters and bidi overrides would break the header line.
const UNSHOWN = /[\p{Cc}\u061C\u200E\u200F\u202A-\u202E\u2066-\u2069]/gu;

const isObject = (v) => v !== null && typeof v === "object" && !Array.isArray(v);
// Absolute: POSIX "/…", a drive "C:\…" or "C:/…", or UNC "\\server\share\…" (the schema's path
// pattern; a test keeps them equal).
export const ABSOLUTE = /^(\/|[A-Za-z]:[\\/]|\\\\)/;
const isPath = (v) => typeof v === "string" && ABSOLUTE.test(v) && !v.includes("\0");
const DRIVE = /^[a-z]:$/;
// A path as compared: POSIX exactly; Windows forms (a drive, or UNC with "\\" or "//") with "/"
// for "\" and in lower case. Repeated separators count once (UNC keeps its leading two), and
// there is no trailing slash except at a root ("/", "c:/").
function key(path) {
  const unc = path.startsWith("\\\\") || /^\/\/[^\\/]/.test(path);
  const windows = unc || !path.startsWith("/");
  const p = windows ? path.replace(/\\/g, "/").toLowerCase() : path;
  const t = (unc ? "/" : "") + p.replace(/\/{2,}/g, "/").replace(/\/+$/, "");
  if (t === "" || t === "/") return unc ? "//" : "/";
  return DRIVE.test(t) ? `${t}/` : t;
}
// The path and the folders that hold it, longest first; a UNC path stops at its server.
function ancestors(path) {
  const out = [path];
  const unc = path.startsWith("//");
  for (let p = path; !p.endsWith("/");) {
    const i = p.lastIndexOf("/");
    if (i < 0 || (unc && i <= 1)) break;
    p = i === 0 ? "/" : DRIVE.test(p.slice(0, i)) ? p.slice(0, i + 1) : p.slice(0, i);
    out.push(p);
  }
  return out;
}
// The machine a row or space lives on, as a key: "" for this computer.
export const machineKey = (machine) => machine ?? "";

const invalid = (problems) => ({ status: "invalid", problems });

// text: the file's content, or null when it is absent.
// -> { status: "ok", groups, problems } | { status: "missing" | "invalid", problems }
// "invalid": the file as a whole is unusable. "ok": problems name the groups that were skipped.
export function parseGroups(text) {
  if (text === null || text === undefined) return { status: "missing", problems: [] };
  if (typeof text !== "string") return invalid(["the file is not text"]);
  let doc;
  try {
    doc = JSON.parse(text.replace(/^\uFEFF/, ""));
  } catch {
    return invalid(["the file is not valid JSON"]);
  }
  if (!isObject(doc)) return invalid(["the file is not a JSON object"]);
  const problems = [];
  if (!("schema" in doc)) problems.push("schema: missing");
  else if (Number.isInteger(doc.schema) && doc.schema > SCHEMA) problems.push(`schema ${doc.schema} is not supported; this version reads schema ${SCHEMA}`);
  else if (doc.schema !== SCHEMA) problems.push(`schema: must be ${SCHEMA}`);
  if (!("groups" in doc)) problems.push("groups: missing");
  else if (!Array.isArray(doc.groups)) problems.push("groups: must be an array");
  if (problems.length) return invalid(problems);
  const groups = [];
  const seen = new Map();
  doc.groups.forEach((g, i) => {
    const at = `groups[${i}]`;
    if (!isObject(g)) return problems.push(`${at}: skipped, not an object`);
    if (typeof g.id !== "string" || !ID.test(g.id)) return problems.push(`${at}: skipped, its id does not match [A-Za-z0-9._-]{1,64}`);
    if (seen.has(g.id)) return problems.push(`${at}: skipped, id "${g.id}" is already used by groups[${seen.get(g.id)}]`);
    seen.set(g.id, i);
    const group = parseGroup(g);
    if (!group) return problems.push(`${at} "${g.id}": skipped, no folder or space`);
    groups.push(group);
  });
  return { status: "ok", groups, problems };
}

// A group's fields; a field or entry of the wrong kind is read as absent.
function parseGroup(g) {
  const folders = Array.isArray(g.folders) ? g.folders.filter(isPath).map(key) : [];
  const spaces = Array.isArray(g.spaces) ? g.spaces.filter((v) => typeof v === "string" && v.length > 0) : [];
  if (!folders.length && !spaces.length) return null;
  const title = typeof g.title === "string" ? [...g.title.replace(UNSHOWN, " ")].slice(0, TITLE).join("").trim() : "";
  return {
    id: g.id,
    title: title || g.id,
    color: knownColor(g.color),
    main: isPath(g.main) ? key(g.main) : folders[0] ?? null,
    folders,
    spaces,
  };
}

// A lookup for groups: space id -> first group, folder -> first group, and file order.
const indexes = new WeakMap();
function index(groups) {
  let found = indexes.get(groups);
  if (found) return found;
  found = { spaces: new Map(), folders: new Map(), order: new Map() };
  groups.forEach((g, i) => {
    found.order.set(g, i);
    for (const s of g.spaces) if (!found.spaces.has(s)) found.spaces.set(s, g);
    for (const f of g.folders) if (!found.folders.has(f)) found.folders.set(f, g);
  });
  indexes.set(groups, found);
  return found;
}

// The group of the longest folder that holds path, by whole path segments ("/srv/ab" is not
// inside "/srv/a"); the earlier group wins a tie.
function longest(at, path) {
  if (!isPath(path)) return null;
  for (const p of ancestors(key(path))) {
    const g = at.folders.get(p);
    if (g) return g;
  }
  return null;
}

// The group a row belongs to: by space id, else by folder, else (a linked worktree) by its repo.
export function matchGroup(row, groups) {
  const at = index(groups);
  const m = row.machine;
  const own = m && row.id.startsWith(m + "/") ? row.id.slice(m.length + 1) : row.id;
  const byId = [at.spaces.get(row.id), at.spaces.get(own)].filter(Boolean);
  if (byId.length) return byId.reduce((a, b) => (at.order.get(b) < at.order.get(a) ? b : a));
  return longest(at, row.folder) ?? (row.linked ? longest(at, row.repo) : null);
}

// rows: the shipped sidebar's rows in its order, { id, machine, folder, repo, linked, tree }
//   (repo: the git common dir or null; tree: set on a worktree row nested under the row before).
// stateByMachine: machineKey -> parseGroups() result.
// -> { order: ids, groupOf: { id: { key, title, color, rank } } }
//   rank: 0 main checkout, 1 other repos and folders, 2 worktrees whose checkout is not open.
// A row and the worktree rows under it move together. Each machine keeps the places its rows
// had among all rows; inside them its groups come first, in file order, then rows in no group.
export function arrange(rows, stateByMachine) {
  const units = [];
  for (const r of rows) {
    const last = units[units.length - 1];
    if (r.tree && last && last.machine === machineKey(r.machine)) last.rows.push(r);
    else units.push({ machine: machineKey(r.machine), rows: [r] });
  }
  const groupOf = {};
  const queue = {};
  for (const machine of new Set(units.map((u) => u.machine))) {
    const mine = units.filter((u) => u.machine === machine);
    const state = stateByMachine?.[machine];
    if (state?.status !== "ok") {
      queue[machine] = mine;
      continue;
    }
    const members = new Map(state.groups.map((g) => [g, []]));
    const rest = [];
    for (const u of mine) {
      const g = matchGroup(u.rows[0], state.groups);
      (g ? members.get(g) : rest).push(u);
    }
    const sorted = [];
    for (const [g, list] of members) {
      const rank = (u) => {
        const head = u.rows[0];
        if (g.main && isPath(head.folder) && key(head.folder) === g.main) return 0;
        return head.linked ? 2 : 1;
      };
      const groupKey = JSON.stringify([machine || null, g.id]);
      for (const [r0, , u] of list.map((u, i) => [rank(u), i, u]).sort((a, b) => a[0] - b[0] || a[1] - b[1])) {
        for (const r of u.rows) groupOf[r.id] = { key: groupKey, title: g.title, color: g.color, rank: r0 };
        sorted.push(u);
      }
    }
    queue[machine] = [...sorted, ...rest];
  }
  const order = [];
  for (const u of units) for (const r of queue[u.machine].shift().rows) order.push(r.id);
  return { order, groupOf };
}

// What decides a machine's file is worth reading again: its spaces, their folders and their order
// (an order another screen wrote may come from a newer file).
// spaces: herdr spaces() -> { machineKey: string }
export function signature(spaces) {
  const parts = {};
  for (const s of spaces) (parts[machineKey(s.machine)] ??= []).push(`${s.id}\u0000${s.folder ?? ""}`);
  const out = {};
  for (const [m, list] of Object.entries(parts)) out[m] = list.join("\u0001");
  return out;
}
