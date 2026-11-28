// SPDX-License-Identifier: Apache-2.0
// Project groups for the spaces sidebar: reads the groups file (docs/groups-file.md) and puts
// the shipped sidebar's rows in group order. No imports, so Herdr and Node run the same code.

export const SCHEMA = 1;
// Relative to the home folder of the machine that owns the spaces.
export const FILE = ".config/herdr-grouped-spaces/groups.json";
export const LIMITS = { bytes: 256 * 1024, groups: 200, folders: 64, spaces: 500, title: 80 };

const ID = /^[A-Za-z0-9._-]{1,64}$/;
const HEX = /^#[0-9A-Fa-f]{6}$/;
// Herdr's theme color names (herdr.d.ts, theme()).
export const THEME_COLORS = Object.freeze([
  "background", "surface", "canvas", "chrome", "popover", "raised", "hover", "selected", "border", "input",
  "foreground", "muted", "dim", "accent", "accent_foreground", "solid", "solid_foreground", "selection",
  "working", "blocked", "done", "idle", "unknown",
  ...Array.from({ length: 16 }, (_, i) => `ansi${i}`),
]);
// A color name a later Herdr or schema may add: read as no color (the default dot).
const NAME = /^[a-z][a-z0-9_]{0,63}$/;
const isColor = (v) => typeof v === "string" && (HEX.test(v) || NAME.test(v));
const knownColor = (v) => (HEX.test(v) || THEME_COLORS.includes(v) ? v : null);

const isObject = (v) => v !== null && typeof v === "object" && !Array.isArray(v);
const isPath = (v) => typeof v === "string" && v.startsWith("/") && v.length <= 4096 && !v.includes("\0");
// "/srv/a/" and "/srv/a" are one folder; "/" stays "/".
const trim = (path) => path.replace(/\/+$/, "") || "/";
// The machine a row or space lives on, as a key: "" for this computer.
export const machineKey = (machine) => machine ?? "";

function utf8Length(text) {
  let n = 0;
  for (const ch of text) {
    const c = ch.codePointAt(0);
    n += c < 0x80 ? 1 : c < 0x800 ? 2 : c < 0x10000 ? 3 : 4;
  }
  return n;
}

const invalid = (problems) => ({ status: "invalid", problems });

// text: the file's content, or null when it is absent.
// -> { status: "ok", groups, notice? } | { status: "missing" | "invalid" | "unsupported", problems }
// notice: a newer schema that declares this one compatible was read (docs/groups-file.md#versioning).
// Every independent problem is listed, in file order; any problem means the file is not used.
export function parseGroups(text) {
  if (text === null || text === undefined) return { status: "missing", problems: [] };
  if (typeof text !== "string") return invalid(["the file is not text"]);
  if (text.length > LIMITS.bytes || utf8Length(text) > LIMITS.bytes) return invalid(["the file is larger than 256 KiB"]);
  let doc;
  try {
    doc = JSON.parse(text.replace(/^\uFEFF/, ""));
  } catch {
    return invalid(["the file is not valid JSON"]);
  }
  if (!isObject(doc)) return invalid(["the file is not a JSON object"]);
  const problems = [];
  const schema = Number.isInteger(doc.schema) && doc.schema >= 1 ? doc.schema : null;
  if (!("schema" in doc)) problems.push("schema: missing");
  else if (schema === null) problems.push("schema: must be an integer of at least 1");
  const compatible = doc.compatible;
  if ("compatible" in doc && (!Number.isInteger(compatible) || compatible < 1 || (schema !== null && compatible > schema))) {
    problems.push("compatible: must be an integer from 1 to schema");
  } else if (schema !== null && schema !== SCHEMA && !(compatible <= SCHEMA)) {
    return { status: "unsupported", problems: [`schema ${schema} is not supported; this version reads schema ${SCHEMA}`] };
  }
  const groups = [];
  if (!("groups" in doc)) problems.push("groups: missing");
  else if (!Array.isArray(doc.groups)) problems.push("groups: must be an array");
  else {
    if (doc.groups.length > LIMITS.groups) problems.push(`groups: more than ${LIMITS.groups} groups`);
    const seen = new Map();
    doc.groups.forEach((g, i) => {
      const group = parseGroup(g, `groups[${i}]`, problems);
      if (!group) return;
      if (seen.has(group.id)) problems.push(`groups[${i}].id: "${group.id}" is already used by groups[${seen.get(group.id)}]`);
      else seen.set(group.id, i);
      groups.push(group);
    });
  }
  if (problems.length) return invalid(problems);
  return schema > SCHEMA
    ? { status: "ok", groups, notice: `written for schema ${schema}; showing what schema ${SCHEMA} understands` }
    : { status: "ok", groups };
}

function parseGroup(g, at, problems) {
  if (!isObject(g)) {
    problems.push(`${at}: must be an object`);
    return null;
  }
  const before = problems.length;
  if (!("id" in g)) problems.push(`${at}.id: missing`);
  else if (typeof g.id !== "string" || !ID.test(g.id)) problems.push(`${at}.id: must match [A-Za-z0-9._-]{1,64}`);
  if ("title" in g && (typeof g.title !== "string" || [...g.title].length > LIMITS.title)) {
    problems.push(`${at}.title: must be a string of up to ${LIMITS.title} characters`);
  }
  if ("color" in g && !isColor(g.color)) {
    problems.push(`${at}.color: must be a theme color name or #rrggbb`);
  }
  if ("main" in g && !isPath(g.main)) problems.push(`${at}.main: must be an absolute path (no ~)`);
  const list = (field, limit, valid, what) => {
    if (!(field in g)) return [];
    const value = g[field];
    if (!Array.isArray(value)) {
      problems.push(`${at}.${field}: must be an array`);
      return null;
    }
    if (value.length > limit) problems.push(`${at}.${field}: more than ${limit} entries`);
    value.forEach((v, k) => { if (!valid(v)) problems.push(`${at}.${field}[${k}]: must be ${what}`); });
    return value;
  };
  const folders = list("folders", LIMITS.folders, isPath, "an absolute path (no ~)");
  const spaces = list("spaces", LIMITS.spaces, (v) => typeof v === "string" && v.length > 0 && v.length <= 256, "a space id");
  if (folders && spaces && !folders.length && !spaces.length) problems.push(`${at}: needs at least one entry in folders or spaces`);
  if (problems.length > before) return typeof g.id === "string" ? { id: g.id } : null;
  const trimmed = folders.map(trim);
  return {
    id: g.id,
    title: g.title || g.id,
    color: "color" in g ? knownColor(g.color) : null,
    main: "main" in g ? trim(g.main) : trimmed[0] ?? null,
    folders: trimmed,
    spaces: [...spaces],
  };
}

// path is inside folder, by whole path segments ("/srv/ab" is not inside "/srv/a").
function inside(path, folder) {
  if (folder === "/") return path.startsWith("/");
  return path === folder || path.startsWith(folder + "/");
}

// The longest folder of any group that holds path; the first group wins a tie.
function longest(groups, path) {
  if (!path || !path.startsWith("/")) return null;
  path = trim(path);
  let best = null, length = -1;
  for (const g of groups) for (const f of g.folders) {
    if (f.length > length && inside(path, f)) {
      best = g;
      length = f.length;
    }
  }
  return best;
}

// The group a row belongs to: by space id, else by folder, else (a linked worktree) by its repo.
export function matchGroup(row, groups) {
  const m = row.machine;
  const own = m && row.id.startsWith(m + "/") ? row.id.slice(m.length + 1) : row.id;
  for (const g of groups) if (g.spaces.includes(row.id) || g.spaces.includes(own)) return g;
  return longest(groups, row.folder) ?? (row.linked ? longest(groups, row.repo) : null);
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
        if (g.main && head.folder && trim(head.folder) === g.main) return 0;
        return head.linked ? 2 : 1;
      };
      const key = JSON.stringify([machine || null, g.id]);
      for (const [r0, , u] of list.map((u, i) => [rank(u), i, u]).sort((a, b) => a[0] - b[0] || a[1] - b[1])) {
        for (const r of u.rows) groupOf[r.id] = { key, title: g.title, color: g.color, rank: r0 };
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
