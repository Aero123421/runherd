import {createRequire} from 'node:module';const require=createRequire(import.meta.url);

// node_modules/@actions/core/lib/command.js
import * as os from "os";

// node_modules/@actions/core/lib/utils.js
function toCommandValue(input) {
  if (input === null || input === void 0) {
    return "";
  } else if (typeof input === "string" || input instanceof String) {
    return input;
  }
  return JSON.stringify(input);
}
function toCommandProperties(annotationProperties) {
  if (!Object.keys(annotationProperties).length) {
    return {};
  }
  return {
    title: annotationProperties.title,
    file: annotationProperties.file,
    line: annotationProperties.startLine,
    endLine: annotationProperties.endLine,
    col: annotationProperties.startColumn,
    endColumn: annotationProperties.endColumn
  };
}

// node_modules/@actions/core/lib/command.js
function issueCommand(command, properties, message) {
  const cmd = new Command(command, properties, message);
  process.stdout.write(cmd.toString() + os.EOL);
}
var CMD_STRING = "::";
var Command = class {
  constructor(command, properties, message) {
    if (!command) {
      command = "missing.command";
    }
    this.command = command;
    this.properties = properties;
    this.message = message;
  }
  toString() {
    let cmdStr = CMD_STRING + this.command;
    if (this.properties && Object.keys(this.properties).length > 0) {
      cmdStr += " ";
      let first = true;
      for (const key in this.properties) {
        if (this.properties.hasOwnProperty(key)) {
          const val = this.properties[key];
          if (val) {
            if (first) {
              first = false;
            } else {
              cmdStr += ",";
            }
            cmdStr += `${key}=${escapeProperty(val)}`;
          }
        }
      }
    }
    cmdStr += `${CMD_STRING}${escapeData(this.message)}`;
    return cmdStr;
  }
};
function escapeData(s) {
  return toCommandValue(s).replace(/%/g, "%25").replace(/\r/g, "%0D").replace(/\n/g, "%0A");
}
function escapeProperty(s) {
  return toCommandValue(s).replace(/%/g, "%25").replace(/\r/g, "%0D").replace(/\n/g, "%0A").replace(/:/g, "%3A").replace(/,/g, "%2C");
}

// node_modules/@actions/core/lib/core.js
import * as os3 from "os";

// node_modules/@actions/core/lib/summary.js
import { EOL as EOL2 } from "os";
import { constants, promises } from "fs";
var __awaiter = function(thisArg, _arguments, P, generator) {
  function adopt(value) {
    return value instanceof P ? value : new P(function(resolve) {
      resolve(value);
    });
  }
  return new (P || (P = Promise))(function(resolve, reject) {
    function fulfilled(value) {
      try {
        step(generator.next(value));
      } catch (e) {
        reject(e);
      }
    }
    function rejected(value) {
      try {
        step(generator["throw"](value));
      } catch (e) {
        reject(e);
      }
    }
    function step(result) {
      result.done ? resolve(result.value) : adopt(result.value).then(fulfilled, rejected);
    }
    step((generator = generator.apply(thisArg, _arguments || [])).next());
  });
};
var { access, appendFile, writeFile } = promises;
var SUMMARY_ENV_VAR = "GITHUB_STEP_SUMMARY";
var Summary = class {
  constructor() {
    this._buffer = "";
  }
  /**
   * Finds the summary file path from the environment, rejects if env var is not found or file does not exist
   * Also checks r/w permissions.
   *
   * @returns step summary file path
   */
  filePath() {
    return __awaiter(this, void 0, void 0, function* () {
      if (this._filePath) {
        return this._filePath;
      }
      const pathFromEnv = process.env[SUMMARY_ENV_VAR];
      if (!pathFromEnv) {
        throw new Error(`Unable to find environment variable for $${SUMMARY_ENV_VAR}. Check if your runtime environment supports job summaries.`);
      }
      try {
        yield access(pathFromEnv, constants.R_OK | constants.W_OK);
      } catch (_a) {
        throw new Error(`Unable to access summary file: '${pathFromEnv}'. Check if the file has correct read/write permissions.`);
      }
      this._filePath = pathFromEnv;
      return this._filePath;
    });
  }
  /**
   * Wraps content in an HTML tag, adding any HTML attributes
   *
   * @param {string} tag HTML tag to wrap
   * @param {string | null} content content within the tag
   * @param {[attribute: string]: string} attrs key-value list of HTML attributes to add
   *
   * @returns {string} content wrapped in HTML element
   */
  wrap(tag, content, attrs = {}) {
    const htmlAttrs = Object.entries(attrs).map(([key, value]) => ` ${key}="${value}"`).join("");
    if (!content) {
      return `<${tag}${htmlAttrs}>`;
    }
    return `<${tag}${htmlAttrs}>${content}</${tag}>`;
  }
  /**
   * Writes text in the buffer to the summary buffer file and empties buffer. Will append by default.
   *
   * @param {SummaryWriteOptions} [options] (optional) options for write operation
   *
   * @returns {Promise<Summary>} summary instance
   */
  write(options) {
    return __awaiter(this, void 0, void 0, function* () {
      const overwrite = !!(options === null || options === void 0 ? void 0 : options.overwrite);
      const filePath = yield this.filePath();
      const writeFunc = overwrite ? writeFile : appendFile;
      yield writeFunc(filePath, this._buffer, { encoding: "utf8" });
      return this.emptyBuffer();
    });
  }
  /**
   * Clears the summary buffer and wipes the summary file
   *
   * @returns {Summary} summary instance
   */
  clear() {
    return __awaiter(this, void 0, void 0, function* () {
      return this.emptyBuffer().write({ overwrite: true });
    });
  }
  /**
   * Returns the current summary buffer as a string
   *
   * @returns {string} string of summary buffer
   */
  stringify() {
    return this._buffer;
  }
  /**
   * If the summary buffer is empty
   *
   * @returns {boolen} true if the buffer is empty
   */
  isEmptyBuffer() {
    return this._buffer.length === 0;
  }
  /**
   * Resets the summary buffer without writing to summary file
   *
   * @returns {Summary} summary instance
   */
  emptyBuffer() {
    this._buffer = "";
    return this;
  }
  /**
   * Adds raw text to the summary buffer
   *
   * @param {string} text content to add
   * @param {boolean} [addEOL=false] (optional) append an EOL to the raw text (default: false)
   *
   * @returns {Summary} summary instance
   */
  addRaw(text, addEOL = false) {
    this._buffer += text;
    return addEOL ? this.addEOL() : this;
  }
  /**
   * Adds the operating system-specific end-of-line marker to the buffer
   *
   * @returns {Summary} summary instance
   */
  addEOL() {
    return this.addRaw(EOL2);
  }
  /**
   * Adds an HTML codeblock to the summary buffer
   *
   * @param {string} code content to render within fenced code block
   * @param {string} lang (optional) language to syntax highlight code
   *
   * @returns {Summary} summary instance
   */
  addCodeBlock(code, lang) {
    const attrs = Object.assign({}, lang && { lang });
    const element = this.wrap("pre", this.wrap("code", code), attrs);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML list to the summary buffer
   *
   * @param {string[]} items list of items to render
   * @param {boolean} [ordered=false] (optional) if the rendered list should be ordered or not (default: false)
   *
   * @returns {Summary} summary instance
   */
  addList(items, ordered = false) {
    const tag = ordered ? "ol" : "ul";
    const listItems = items.map((item) => this.wrap("li", item)).join("");
    const element = this.wrap(tag, listItems);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML table to the summary buffer
   *
   * @param {SummaryTableCell[]} rows table rows
   *
   * @returns {Summary} summary instance
   */
  addTable(rows) {
    const tableBody = rows.map((row) => {
      const cells = row.map((cell) => {
        if (typeof cell === "string") {
          return this.wrap("td", cell);
        }
        const { header, data, colspan, rowspan } = cell;
        const tag = header ? "th" : "td";
        const attrs = Object.assign(Object.assign({}, colspan && { colspan }), rowspan && { rowspan });
        return this.wrap(tag, data, attrs);
      }).join("");
      return this.wrap("tr", cells);
    }).join("");
    const element = this.wrap("table", tableBody);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds a collapsable HTML details element to the summary buffer
   *
   * @param {string} label text for the closed state
   * @param {string} content collapsable content
   *
   * @returns {Summary} summary instance
   */
  addDetails(label, content) {
    const element = this.wrap("details", this.wrap("summary", label) + content);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML image tag to the summary buffer
   *
   * @param {string} src path to the image you to embed
   * @param {string} alt text description of the image
   * @param {SummaryImageOptions} options (optional) addition image attributes
   *
   * @returns {Summary} summary instance
   */
  addImage(src, alt, options) {
    const { width, height } = options || {};
    const attrs = Object.assign(Object.assign({}, width && { width }), height && { height });
    const element = this.wrap("img", null, Object.assign({ src, alt }, attrs));
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML section heading element
   *
   * @param {string} text heading text
   * @param {number | string} [level=1] (optional) the heading level, default: 1
   *
   * @returns {Summary} summary instance
   */
  addHeading(text, level) {
    const tag = `h${level}`;
    const allowedTag = ["h1", "h2", "h3", "h4", "h5", "h6"].includes(tag) ? tag : "h1";
    const element = this.wrap(allowedTag, text);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML thematic break (<hr>) to the summary buffer
   *
   * @returns {Summary} summary instance
   */
  addSeparator() {
    const element = this.wrap("hr", null);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML line break (<br>) to the summary buffer
   *
   * @returns {Summary} summary instance
   */
  addBreak() {
    const element = this.wrap("br", null);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML blockquote to the summary buffer
   *
   * @param {string} text quote text
   * @param {string} cite (optional) citation url
   *
   * @returns {Summary} summary instance
   */
  addQuote(text, cite) {
    const attrs = Object.assign({}, cite && { cite });
    const element = this.wrap("blockquote", text, attrs);
    return this.addRaw(element).addEOL();
  }
  /**
   * Adds an HTML anchor tag to the summary buffer
   *
   * @param {string} text link text/content
   * @param {string} href hyperlink
   *
   * @returns {Summary} summary instance
   */
  addLink(text, href) {
    const element = this.wrap("a", text, { href });
    return this.addRaw(element).addEOL();
  }
};
var _summary = new Summary();

// node_modules/@actions/core/lib/platform.js
import os2 from "os";

// node_modules/@actions/io/lib/io-util.js
import * as fs from "fs";
var { chmod, copyFile, lstat, mkdir, open, readdir, rename, rm, rmdir, stat, symlink, unlink } = fs.promises;
var IS_WINDOWS = process.platform === "win32";
var READONLY = fs.constants.O_RDONLY;

// node_modules/@actions/exec/lib/toolrunner.js
var IS_WINDOWS2 = process.platform === "win32";

// node_modules/@actions/core/lib/platform.js
var platform = os2.platform();
var arch = os2.arch();

// node_modules/@actions/core/lib/core.js
var ExitCode;
(function(ExitCode2) {
  ExitCode2[ExitCode2["Success"] = 0] = "Success";
  ExitCode2[ExitCode2["Failure"] = 1] = "Failure";
})(ExitCode || (ExitCode = {}));
function getInput(name, options) {
  const val = process.env[`INPUT_${name.replace(/ /g, "_").toUpperCase()}`] || "";
  if (options && options.required && !val) {
    throw new Error(`Input required and not supplied: ${name}`);
  }
  if (options && options.trimWhitespace === false) {
    return val;
  }
  return val.trim();
}
function getMultilineInput(name, options) {
  const inputs = getInput(name, options).split("\n").filter((x) => x !== "");
  if (options && options.trimWhitespace === false) {
    return inputs;
  }
  return inputs.map((input) => input.trim());
}
function warning(message, properties = {}) {
  issueCommand("warning", toCommandProperties(properties), message instanceof Error ? message.toString() : message);
}
function info(message) {
  process.stdout.write(message + os3.EOL);
}
function getState(name) {
  return process.env[`STATE_${name}`] || "";
}

// src/save.js
import { lstatSync as lstatSync2, writeFileSync } from "node:fs";

// src/common.js
import path from "node:path";
var isSameKey = (a, b) => {
  if (typeof a !== "string" || typeof b !== "string") return false;
  if (process.env.RUNHERD_URL) return a === b;
  return a.localeCompare(b, void 0, { sensitivity: "accent" }) === 0;
};
function isAllowed(what) {
  const mode = (process.env.ACTIONS_CACHE_MODE || "").trim().toLowerCase();
  const modes = { none: [], read: ["read"], write: ["read", "write"], "write-only": ["write"] };
  return modes[mode]?.includes(what) ?? true;
}
var marker = () => path.join(process.env.RUNNER_TEMP, "runherd-cache");
var besideVolumes = (paths) => [...paths, marker()];
var size = (bytes) => bytes < 1e6 ? `${Math.ceil(bytes / 1e3)} kB` : `${(bytes / 1e6).toFixed(bytes < 1e7 ? 1 : 0)} MB`;
var end = () => process.stdout.write("", () => process.exit());

// src/volumes.js
import { createHash } from "node:crypto";
import { lstatSync, opendirSync, realpathSync } from "node:fs";
import http from "node:http";
import os4 from "node:os";
import path2 from "node:path";
var MAX_VOLUMES = 12;
var VOLUME_TIMEOUT_MS = 15 * 6e4;
var workspace = () => process.env.GITHUB_WORKSPACE || process.cwd();
function toAbsolute(p) {
  if (p === "~" || p.startsWith("~/")) p = os4.homedir() + p.slice(1);
  return path2.resolve(workspace(), p);
}
function isGlobPattern(p) {
  return /[*?[\]{}\\#]/.test(p);
}
var MAX_BRACE_EXPANSIONS = 256;
function expandBraces(pattern, max = MAX_BRACE_EXPANSIONS) {
  const results = [];
  const work = [pattern];
  while (work.length > 0) {
    const cur = work.pop();
    let open2 = -1;
    let close = -1;
    let depth = 0;
    let commas = [];
    let escaped = false;
    for (let i = 0; i < cur.length; i++) {
      const ch = cur[i];
      if (escaped) {
        escaped = false;
        continue;
      }
      if (ch === "\\") {
        escaped = true;
        continue;
      }
      if (ch === "{") {
        if (depth === 0) {
          open2 = i;
          commas = [];
        }
        depth++;
      } else if (ch === "}") {
        if (depth === 0) return null;
        depth--;
        if (depth === 0) {
          close = i;
          break;
        }
      } else if (ch === "," && depth === 1) {
        commas.push(i);
      }
    }
    if (depth !== 0) return null;
    if (open2 === -1) {
      results.push(cur);
      if (results.length > max) return null;
      continue;
    }
    if (commas.length === 0) {
      work.push(
        cur.slice(0, open2) + "\\" + cur[open2] + cur.slice(open2 + 1, close) + "\\" + cur[close] + cur.slice(close + 1)
      );
      continue;
    }
    const prefix = cur.slice(0, open2);
    const suffix = cur.slice(close + 1);
    const cuts = [open2, ...commas, close];
    if (results.length + work.length + (cuts.length - 1) > max) return null;
    for (let k = cuts.length - 2; k >= 0; k--) {
      const part = cur.slice(cuts[k] + 1, cuts[k + 1]);
      work.push(prefix + part + suffix);
    }
  }
  return results;
}
function segmentToRegex(seg) {
  let re = "^";
  for (let i = 0; i < seg.length; i++) {
    const ch = seg[i];
    if (ch === "\\" && i + 1 < seg.length) {
      re += seg[++i].replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    } else if (ch === "*") {
      re += "[^/]*";
    } else if (ch === "?") {
      re += "[^/]";
    } else if (ch === "[") {
      let j = i + 1;
      let body = "";
      if (j < seg.length && (seg[j] === "!" || seg[j] === "^")) {
        body += "^";
        j++;
      }
      if (j < seg.length && seg[j] === "]") {
        body += "\\]";
        j++;
      }
      while (j < seg.length && seg[j] !== "]") {
        const c = seg[j++];
        body += c === "\\" && j < seg.length ? "\\" + seg[j++] : c;
      }
      if (j < seg.length && seg[j] === "]") {
        re += `[${body}]`;
        i = j;
      } else {
        re += "\\[";
      }
    } else {
      re += ch.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    }
  }
  return new RegExp(re + "$");
}
function singleGlobOverlaps(plainAbs, globPattern) {
  const globAbs = toAbsolute(globPattern);
  const plainParsed = path2.parse(plainAbs);
  const globParsed = path2.parse(globAbs);
  if (plainParsed.root !== globParsed.root) return false;
  const plainSegs = plainAbs.slice(plainParsed.root.length).split(path2.sep).filter(Boolean);
  const globSegs = globAbs.slice(globParsed.root.length).split(path2.sep).filter(Boolean);
  const max = Math.max(plainSegs.length, globSegs.length);
  for (let i = 0; i < max; i++) {
    if (i >= globSegs.length || i >= plainSegs.length) return true;
    if (globSegs[i] === "**") return true;
    if (!segmentToRegex(globSegs[i]).test(plainSegs[i])) return false;
  }
  return true;
}
function globOverlaps(plainAbs, globPattern) {
  if (!/[{}]/.test(globPattern)) return singleGlobOverlaps(plainAbs, globPattern);
  const expanded = expandBraces(globPattern);
  if (!expanded) return true;
  return expanded.some((pat) => singleGlobOverlaps(plainAbs, pat));
}
function volumeWorkspaceProblem(p) {
  const ws = path2.resolve(workspace());
  let realWs;
  try {
    realWs = realpathSync(ws);
  } catch {
    return "workspace does not exist";
  }
  const abs = toAbsolute(p);
  const rel = path2.relative(ws, abs);
  if (rel === "" || rel === ".." || rel.startsWith(".." + path2.sep) || path2.isAbsolute(rel)) {
    return "it is outside the workspace";
  }
  let cur = realWs;
  for (const seg of rel.split(path2.sep).filter(Boolean)) {
    cur = path2.join(cur, seg);
    let st;
    try {
      st = lstatSync(cur, { throwIfNoEntry: false });
    } catch {
      return "it could not be inspected safely";
    }
    if (!st) break;
    if (st.isSymbolicLink()) return "it or a parent directory is a symlink";
  }
  return null;
}
function classifyVolumePaths(paths, { restoring = false } = {}) {
  if (!process.env.RUNHERD_URL || paths.some((p) => p.startsWith("!"))) {
    return { volumes: [], skipped: [] };
  }
  const plain = paths.filter((p) => !isGlobPattern(p));
  const globs = paths.filter((p) => isGlobPattern(p) && !p.trim().startsWith("#"));
  const inside = (p, q) => toAbsolute(p).startsWith(toAbsolute(q) + path2.sep);
  const absCounts = /* @__PURE__ */ new Map();
  for (const p of plain) {
    const abs = toAbsolute(p);
    absCounts.set(abs, (absCounts.get(abs) || 0) + 1);
  }
  const volumes = [];
  const skipped = [];
  for (const p of plain) {
    const abs = toAbsolute(p);
    if ((absCounts.get(abs) || 0) > 1) {
      continue;
    }
    if (plain.some((q) => q !== p && (inside(p, q) || inside(q, p)))) {
      continue;
    }
    if (globs.some((g) => globOverlaps(abs, g))) {
      skipped.push({ path: p, reason: "it overlaps a pattern in path" });
      continue;
    }
    const problem = volumeWorkspaceProblem(p);
    if (problem) {
      skipped.push({ path: p, reason: problem });
      continue;
    }
    if (restoring) {
      const reason = restoreTargetProblem(abs);
      if (reason) {
        skipped.push({ path: p, reason });
        continue;
      }
    }
    if (volumes.length >= MAX_VOLUMES) {
      skipped.push({ path: p, reason: `at most ${MAX_VOLUMES} volumes are supported per job` });
      continue;
    }
    volumes.push(p);
  }
  return { volumes, skipped };
}
function restoreTargetProblem(abs) {
  try {
    const st = lstatSync(abs, { throwIfNoEntry: false });
    if (!st) return;
    if (!st.isDirectory()) return `${abs} is not a directory`;
    const dir = opendirSync(abs);
    try {
      if (dir.readSync()) return `${abs} exists and is not empty`;
    } finally {
      dir.closeSync();
    }
  } catch {
    return "it could not be inspected safely";
  }
}
function volumePaths(paths) {
  return classifyVolumePaths(paths).volumes;
}
var saveVolume = (p, key, timeoutMs) => call("save", p, { key }, timeoutMs ?? VOLUME_TIMEOUT_MS);
function call(what, p, fields, timeoutMs) {
  const version = ["erofs", p, process.platform, process.arch, process.getuid?.()].join("|");
  const body = JSON.stringify({
    ...fields,
    workspace: workspace(),
    path: toAbsolute(p),
    version: createHash("sha256").update(version).digest("hex")
  });
  return new Promise((resolve, reject) => {
    let settled = false;
    const fail = (error) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      reject(error);
    };
    const succeed = (value) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve(value);
    };
    const request = http.request(`${process.env.RUNHERD_URL}/_runherd/volumes/${what}`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${process.env.ACTIONS_RUNTIME_TOKEN}` }
    });
    const timer = setTimeout(() => {
      request.destroy(new Error(`the helper of this VM did not finish within ${Math.ceil(timeoutMs / 1e3)} s`));
    }, timeoutMs);
    timer.unref?.();
    request.on("error", fail);
    request.on("response", async (response) => {
      try {
        const answer = JSON.parse(Buffer.concat(await response.toArray()).toString());
        if (response.statusCode === 200) return succeed(answer);
        fail(Object.assign(new Error(answer.message), { code: answer.code }));
      } catch {
        fail(new Error(`the helper of this VM gave an answer that makes no sense (status ${response.statusCode})`));
      }
    });
    request.end(body);
  });
}
var isUnsupported = (error) => error.code === "unsupported";

// src/save.js
process.on("uncaughtException", (error) => warning(error.message));
save().catch((error) => warning(error.message)).finally(end);
async function save() {
  const state = getState("found");
  if (!state) return;
  const { key, paths: savedPaths, volumes, unfit, rest, restKey } = JSON.parse(state);
  const paths = Array.isArray(savedPaths) ? savedPaths : getMultilineInput("path", { required: true });
  const volumeHits = Object.assign(/* @__PURE__ */ Object.create(null), volumes);
  const done = new Set(Object.keys(volumeHits).filter((p) => isSameKey(volumeHits[p], key)));
  const isDirectory2 = (p) => lstatSync2(toAbsolute(p), { throwIfNoEntry: false })?.isDirectory();
  const fits = (p) => !done.has(p) && !unfit.includes(p) && isDirectory2(p);
  const directories = isAllowed("write") ? volumePaths(paths).filter(fits) : [];
  await Promise.all(
    directories.map(async (p) => {
      const start = Date.now();
      try {
        const answer = await saveVolume(p, key);
        const took = ((Date.now() - start) / 1e3).toFixed(1);
        if (answer.saved) {
          info(`${p}: saved ${size(answer.size)} in ${took} s with key: ${key}`);
          done.add(p);
        } else {
          info(`${p} was not saved: ${answer.message}`);
          if (answer.already_exists || /already exists|exists already|entry exists|with this key already|saved already|is saving this key/i.test(answer.message || "")) {
            done.add(p);
          }
        }
      } catch (error) {
        if (isUnsupported(error)) return;
        warning(`${p} was not saved: ${error.message}`);
      }
    })
  );
  let normal = paths.filter((p) => !done.has(p));
  const sameRest = Array.isArray(savedPaths) && Array.isArray(rest) && normal.length === rest.length && normal.every((p, i) => p === rest[i]);
  if (normal.length === 0 || isSameKey(restKey, key) && sameRest) {
    if (!directories.some((p) => done.has(p))) info(`Cache hit occurred on the primary key ${key}, not saving cache.`);
    return;
  }
  if (normal.length < paths.length) {
    normal = besideVolumes(normal);
    writeFileSync(marker(), "");
  }
  const cache = await import("./cache.js");
  if (!cache.isFeatureAvailable()) return;
  if (await cache.saveCache(normal, key) !== -1) info(`Cache saved with key: ${key}`);
}
