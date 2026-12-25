"use strict";

const $ = (id) => document.getElementById(id);
const enc = encodeURIComponent;
const isMac = /Mac|iPhone|iPad/.test(navigator.platform);

let cwd = "";
let entries = [];          // everything in the folder
let found = null;          // search results, named by their path from cwd; null = not searching
let nextQuery = "";        // search to run in the folder being opened
let nextSelected = null;   // item to select in the folder being opened
let shown = [];            // filtered and sorted
let selected = new Set();  // names
let anchor = null;         // where a shift-selection starts
let cursor = null;         // the item the keyboard is on
let readOnly = true;
let disk = null;
let dragged = null;        // paths being dragged
let renaming = false;
let uploading = null;      // the AbortController of the running upload
let touch = false;

const errors = {
  400: "內容不正確", 403: "沒有權限", 404: "找不到檔案或資料夾", 409: "同名的項目已存在",
  429: "嘗試次數過多，請稍後再試",
};

function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children);
  return node;
}

function icon(id, className = "") {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  const use = document.createElementNS(ns, "use");
  use.setAttribute("href", "#i-" + id);
  svg.setAttribute("class", className);
  svg.setAttribute("aria-hidden", "true");
  svg.append(use);
  return svg;
}

const join = (dir, name) => (dir ? dir + "/" + name : name);
const parent = (path) => path.split("/").slice(0, -1).join("/");
const base = (path) => path.split("/").pop();
const hashFor = (path) => "#/" + path.split("/").map(enc).join("/");

let toastTimer;
function toast(text) {
  clearTimeout(toastTimer);
  $("toast").textContent = text;
  $("toast").hidden = !text;
  toastTimer = setTimeout(() => { $("toast").hidden = true; }, 5000);
}

// Settings are a convenience; storage may be unavailable.
function recall(key, fallback) {
  try { return localStorage.getItem("hako-" + key) ?? fallback; } catch { return fallback; }
}
function remember(key, value) {
  try { localStorage.setItem("hako-" + key, value); } catch { /* not kept */ }
}

function showLogin() {
  $("app").hidden = true;
  $("login").hidden = false;
  $("accounts").close();
  $("backup").close();
  $("audit").close();
  $($("user").value ? "password" : "user").focus();
}

function check(code) {
  if (code >= 200 && code < 300) return;
  if (code === 401) {
    showLogin();
    throw new Error("請重新登入");
  }
  throw new Error(errors[code] || "操作失敗（" + code + "）");
}

async function api(method, url, body, signal) {
  let res;
  try {
    res = await fetch("api/" + url, { method, body: body && JSON.stringify(body), signal });
  } catch {
    throw new Error("無法連線到伺服器");
  }
  check(res.status);
  return res;
}

const list = async (path) => (await api("GET", "list?path=" + enc(path))).json();

// --- descriptions ---

// Decimal units, as disks are sold and as Finder shows them.
function formatSize(n) {
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  let i = 0;
  while (n >= 999.5 && i < units.length - 1) { n /= 1000; i++; }
  return (i && n < 9.95 ? n.toFixed(1) : Math.round(n)) + " " + units[i];
}

const timeFormat = new Intl.DateTimeFormat("zh-TW", { hour: "2-digit", minute: "2-digit", hour12: false });
const dateFormat = new Intl.DateTimeFormat("zh-TW", { year: "numeric", month: "numeric", day: "numeric" });
function formatTime(ms) {
  if (!ms) return "";
  const date = new Date(ms);
  const day = new Date();
  let label = dateFormat.format(date);
  if (date.toDateString() === day.toDateString()) label = "今天";
  day.setDate(day.getDate() - 1);
  if (date.toDateString() === day.toDateString()) label = "昨天";
  return label + " " + timeFormat.format(date);
}

const kinds = [
  ["image", "圖片", "jpg jpeg png gif webp avif heic svg bmp tif tiff psd"],
  ["video", "影片", "mp4 webm mov mkv avi m4v"],
  ["audio", "音訊", "mp3 m4a ogg wav flac aac"],
  ["pdf", "PDF", "pdf"],
  ["doc", "文件", "txt md rtf doc docx odt pages log"],
  ["sheet", "試算表", "csv tsv xls xlsx ods numbers"],
  ["slides", "簡報", "ppt pptx odp key"],
  ["archive", "壓縮檔", "zip rar 7z tar gz tgz xz bz2 zst"],
  ["code", "程式碼", "js ts go py sh css html json yaml yml toml ini conf xml c h cpp rs java rb php sql"],
];
const kindOf = new Map(kinds.flatMap(([id, label, exts]) => exts.split(" ").map((x) => [x, { id, label }])));
function extension(path) {
  const name = base(path);
  return name.lastIndexOf(".") > 0 ? name.slice(name.lastIndexOf(".") + 1).toLowerCase() : "";
}
function kind(e) {
  if (e.dir) return { id: "folder", label: "資料夾" };
  const ext = extension(e.name);
  return kindOf.get(ext) || { id: "other", label: ext && ext.length <= 5 ? ext.toUpperCase() + " 檔案" : "檔案" };
}
// What the server shows in the browser instead of sending as a download.
const viewable = /\.(jpe?g|png|gif|webp|avif|mp4|webm|mp3|m4a|ogg|wav|flac|pdf|txt|md|log|csv|json|ya?ml|toml|ini|conf|go|py|js|ts|css|sh)$/i;

// --- loading ---

async function load() {
  let path;
  try {
    path = location.hash.replace(/^#\/?/, "").split("/").filter(Boolean).map(decodeURIComponent).join("/");
  } catch {
    path = "";
  }
  if (path !== cwd) {
    selected.clear();
    anchor = cursor = null;
    $("filter").value = nextQuery;
    nextQuery = "";
    found = null;
    $("files").scrollTop = 0;
  }
  cwd = path;
  let data;
  let top;
  try {
    [data, top] = await Promise.all([list(path), path ? list("") : null]);
  } catch (e) {
    if (path !== cwd || !$("login").hidden) return;
    entries = [];
    render();
    toast(e.message);
    return;
  }
  if (path !== cwd) return; // the user has moved on
  entries = data.entries;
  readOnly = data.readOnly;
  $("admin").hidden = !data.admin;
  $("who").textContent = data.user;
  document.querySelectorAll(".write").forEach((b) => { b.hidden = readOnly; });
  renderPlaces((top || data).entries);
  await search();
  if (nextSelected !== null && path === cwd) {
    const name = nextSelected;
    nextSelected = null;
    if (!shown.some((e) => e.name === name)) return;
    select(name);
    itemNode(name).scrollIntoView({ block: "nearest" });
  }
}

// Shows what the search field asks for, or the whole folder if it is empty.
let searchRequest;
async function search() {
  clearTimeout(searchTimer);
  searchRequest?.abort();
  const query = $("filter").value.trim();
  if (!query) {
    found = null;
    render();
    return;
  }
  const request = searchRequest = new AbortController();
  try {
    const data = await (await api("GET", "search?path=" + enc(cwd) + "&q=" + enc(query), undefined, request.signal)).json();
    if (request.signal.aborted) return;
    found = { query, ...data };
    render();
  } catch (e) {
    if (!request.signal.aborted) toast(e.message);
  }
}
let searchTimer;
function searchSoon() {
  clearTimeout(searchTimer);
  searchTimer = setTimeout(search, 200);
}

async function loadStorage() {
  let s;
  try {
    s = await (await api("GET", "storage")).json();
  } catch {
    $("storage").hidden = true;
    return;
  }
  disk = s.diskTotal ? s : null;
  $("disk").hidden = $("disk-text").hidden = !disk;
  if (disk) {
    const percent = Math.round(s.diskUsed / (s.diskUsed + s.diskFree) * 100);
    $("disk-fill").style.width = percent + "%";
    $("disk").setAttribute("aria-valuenow", percent);
    $("disk").classList.toggle("full", percent >= 90);
    $("disk-text").textContent = "磁碟剩餘 " + formatSize(s.diskFree) + "，共 " + formatSize(s.diskTotal);
  }
  $("files-text").textContent = "hako 使用 " + formatSize(s.filesSize) + "，" + s.files.toLocaleString() + " 個檔案";
  $("storage").hidden = false;
  renderCount();
}

async function refresh() {
  if ($("app").hidden) return;
  await load();
  loadStorage();
  if (!$("admin").hidden) loadBackup().catch(() => {});
}

// --- drawing ---

let sort = recall("sort", "name");
let descending = recall("descending", "") === "1";
let view = recall("view", "icons");

function arrange() {
  const byName = (a, b) => base(a.name).localeCompare(base(b.name), "zh-TW", { numeric: true }) ||
    a.name.localeCompare(b.name, "zh-TW", { numeric: true });
  const compare = {
    name: byName,
    mtime: (a, b) => a.mtime - b.mtime || byName(a, b),
    size: (a, b) => a.size - b.size || byName(a, b),
    kind: (a, b) => kind(a).label.localeCompare(kind(b).label, "zh-TW") || byName(a, b),
  }[sort] || byName;
  shown = [...(found ? found.entries : entries)]
    .sort((a, b) => b.dir - a.dir || (descending ? -compare(a, b) : compare(a, b)));
}

function renderPlaces(top) {
  const current = cwd.split("/")[0];
  const place = (name, path) => {
    const a = el("a", { className: "place" + (path === current ? " current" : ""), href: hashFor(path), draggable: false },
      icon("folder"), el("span", { textContent: name }));
    return dropTarget(a, path);
  };
  $("places").replaceChildren(place("所有檔案", ""),
    ...top.filter((e) => e.dir).sort((a, b) => a.name.localeCompare(b.name, "zh-TW", { numeric: true }))
      .map((e) => place(e.name, e.name)));
}

function render() {
  if (renaming) return; // drawn again when it ends
  arrange();
  const names = new Set(shown.map((e) => e.name));
  selected = new Set([...selected].filter((n) => names.has(n)));
  $("app").classList.toggle("icons", view === "icons");
  $("app").classList.toggle("list", view !== "icons");
  $("view-icons").setAttribute("aria-pressed", view === "icons");
  $("view-list").setAttribute("aria-pressed", view !== "icons");
  document.querySelectorAll("#columns button").forEach((b) => {
    if (b.dataset.sort === sort) b.setAttribute("aria-sort", descending ? "descending" : "ascending");
    else b.removeAttribute("aria-sort");
  });

  $("title").textContent = cwd ? base(cwd) : "所有檔案";
  document.title = (cwd ? base(cwd) + " - " : "") + "hako";
  const parts = cwd ? cwd.split("/") : [];
  const crumbs = [dropTarget(el("a", { href: "#/", textContent: "所有檔案", draggable: false }), "")];
  parts.forEach((part, i) => {
    const path = parts.slice(0, i + 1).join("/");
    crumbs.push("›", dropTarget(el("a", { href: hashFor(path), textContent: part, draggable: false }), path));
  });
  $("crumbs").replaceChildren(...crumbs);

  $("found").hidden = !found;
  $("search-all").hidden = !cwd;
  if (found) {
    $("found-text").textContent = "在「" + (cwd ? base(cwd) : "所有檔案") + "」" + (cwd ? "和子資料夾" : "") +
      "搜尋「" + found.query + "」" + (found.more ? "，結果太多，只顯示前 " + shown.length + " 個" : "");
  }
  $("files").replaceChildren(...shown.map(renderItem));
  if (!shown.length) {
    $("files").append(el("p", {
      className: "empty",
      textContent: found ? "找不到名稱符合的檔案或資料夾" : readOnly ? "這個資料夾是空的" : "這個資料夾是空的，把檔案拖進來就能上傳",
    }));
  }
  renderSelection();
}

function renderItem(e, i) {
  const k = kind(e);
  const ext = extension(e.name);
  const picture = el("span", { className: "icon " + k.id }, icon(e.dir ? "folder" : "file"));
  if (!e.dir && ext && ext.length <= 5) picture.append(el("span", { className: "ext", textContent: ext.toUpperCase() }));
  const more = el("button", { className: "item-more", tabIndex: -1 }, icon("more", "line"));
  more.setAttribute("aria-label", e.name + " 的動作");
  const main = el("span", { className: "main" }, picture, el("span", { className: "name", textContent: base(e.name) }));
  if (found) {
    const folder = parent(join(cwd, e.name));
    main.append(el("span", { className: "where", textContent: folder || "所有檔案" }));
  }
  const node = el("div", { className: "item", id: "item-" + i, draggable: !readOnly, title: e.name },
    main,
    el("span", { className: "meta mtime", textContent: formatTime(e.mtime) }),
    el("span", { className: "meta size", textContent: e.dir ? "–" : formatSize(e.size) }),
    el("span", { className: "meta kind", textContent: k.label }),
    more);
  node.setAttribute("role", "option");
  node.dataset.name = e.name;
  return e.dir ? dropTarget(node, join(cwd, e.name)) : node;
}

function renderSelection() {
  let active = "";
  for (const node of $("files").querySelectorAll(".item")) {
    const on = selected.has(node.dataset.name);
    node.classList.toggle("selected", on);
    node.setAttribute("aria-selected", on);
    if (node.dataset.name === cursor) active = node.id;
  }
  $("files").setAttribute("aria-activedescendant", active);
  renderCount();
}

function renderCount() {
  let text = shown.length.toLocaleString() + " 個項目";
  if (selected.size) {
    const size = chosen().reduce((sum, e) => sum + e.size, 0);
    text = "已選 " + selected.size.toLocaleString() + " 個，共 " + shown.length.toLocaleString() + " 個" +
      (size ? "（" + formatSize(size) + "）" : "");
  }
  $("count").textContent = text + (disk ? "，剩餘 " + formatSize(disk.diskFree) : "");
}

// --- selection ---

const chosen = () => shown.filter((e) => selected.has(e.name));
const itemNode = (name) => [...$("files").querySelectorAll(".item")].find((n) => n.dataset.name === name);

function select(name, { toggle = false, range = false } = {}) {
  if (range && anchor !== null) {
    const [a, b] = [anchor, name].map((n) => shown.findIndex((e) => e.name === n));
    selected = new Set(shown.slice(Math.min(a, b), Math.max(a, b) + 1).map((e) => e.name));
  } else if (toggle) {
    if (!selected.delete(name)) selected.add(name);
    anchor = name;
  } else {
    selected = new Set([name]);
    anchor = name;
  }
  cursor = name;
  renderSelection();
}

function clearSelection() {
  selected.clear();
  anchor = cursor = null;
  renderSelection();
}

function moveCursor(step, range) {
  if (!shown.length) return;
  const i = shown.findIndex((e) => e.name === cursor);
  const next = i < 0 ? 0 : i + step;
  if (next < 0 || next >= shown.length) return;
  select(shown[next].name, { range });
  itemNode(cursor).scrollIntoView({ block: "nearest" });
}

// --- actions ---

// The selected paths, without those inside a folder that is also selected.
function chosenPaths() {
  const paths = chosen().map((e) => join(cwd, e.name));
  return paths.filter((p) => !paths.some((other) => p.startsWith(other + "/")));
}

function showInFolder(e) {
  const path = join(cwd, e.name);
  nextSelected = base(path);
  $("filter").value = "";
  if (parent(path) === cwd) load();
  else location.hash = hashFor(parent(path));
}

const urlOf = (e) => "api/file?path=" + enc(join(cwd, e.name));

function open(e) {
  if (e.dir) {
    location.hash = hashFor(join(cwd, e.name));
  } else if (viewable.test(e.name)) {
    el("a", { href: urlOf(e), target: "_blank", rel: "noopener" }).click();
  } else {
    download([e]);
  }
}

async function download(files) {
  for (const e of files) {
    el("a", { href: urlOf(e) + "&dl=1", download: base(e.name) }).click();
    await new Promise((r) => setTimeout(r, 300)); // browsers drop downloads started together
  }
}

// Runs one request per item and reports what failed.
async function each(items, request, done) {
  const failed = [];
  for (const item of items) {
    try {
      await api(...request(item));
    } catch (e) {
      failed.push(base(item) + "（" + e.message + "）");
      if ($("app").hidden) return;
    }
  }
  await refresh();
  const ok = items.length - failed.length;
  toast([ok ? done(ok) : "", failed.length ? "失敗：" + failed.join("、") : ""].filter(Boolean).join("；"));
}

function moveTo(paths, dir) {
  return each(paths, (p) => ["POST", "move?from=" + enc(p) + "&to=" + enc(join(dir, base(p)))],
    (n) => "已將 " + (n === 1 && paths.length === 1 ? base(paths[0]) : n + " 個項目") + " 移到 " + (dir ? base(dir) : "所有檔案"));
}

function askMove() {
  const paths = chosenPaths();
  const dir = prompt("移到哪個資料夾？輸入完整路徑，例如 文件/2026；留空代表最上層", cwd);
  if (dir !== null) moveTo(paths, dir.split("/").filter(Boolean).join("/"));
}

function remove() {
  const items = chosen();
  if (!items.length || readOnly) return;
  const paths = chosenPaths();
  const what = paths.length > 1 ? "這 " + paths.length + " 個項目" : "「" + base(paths[0]) + "」";
  if (!confirm("要永久刪除" + what + (items.some((e) => e.dir) ? "，以及資料夾裡的所有內容" : "") + "嗎？無法復原。")) return;
  each(paths, (p) => ["DELETE", "file?path=" + enc(p)], (n) => "已刪除 " + n + " 個項目");
}

async function mkdir() {
  let name = "未命名資料夾";
  for (let i = 2; entries.some((e) => e.name === name); i++) name = "未命名資料夾 " + i;
  try {
    await api("POST", "mkdir?path=" + enc(join(cwd, name)));
  } catch (e) {
    return toast(e.message);
  }
  $("filter").value = "";
  await refresh();
  if (!entries.some((e) => e.name === name)) return;
  select(name);
  rename();
}

// Edits the name in place.
function rename() {
  const e = chosen()[0];
  if (selected.size !== 1 || readOnly || renaming) return;
  const node = itemNode(e.name);
  const label = node.querySelector(".name");
  const oldName = base(e.name);
  const input = el("input", { value: oldName, spellcheck: false });
  input.setAttribute("aria-label", "新名稱");
  renaming = true;
  node.draggable = false;
  label.replaceWith(input);
  node.scrollIntoView({ block: "nearest" });
  input.focus();
  const ext = extension(e.name);
  input.setSelectionRange(0, e.dir || !ext ? oldName.length : oldName.length - ext.length - 1);

  let ended = false;
  const end = async (save) => {
    if (ended) return;
    ended = true;
    renaming = false;
    const name = input.value.trim();
    let problem = "";
    if (save && name && name !== oldName) {
      if (name.includes("/") || name === "." || name === "..") {
        problem = "名稱不能包含 /，也不能是 . 或 ..";
      } else {
        try {
          const renamed = join(parent(e.name), name);
          await api("POST", "move?from=" + enc(join(cwd, e.name)) + "&to=" + enc(join(cwd, renamed)));
          selected = new Set([renamed]);
          anchor = cursor = renamed;
        } catch (err) {
          problem = err.message;
        }
      }
    }
    if ($("app").hidden) return;
    await load();
    $("files").focus({ preventScroll: true });
    if (problem) toast(problem);
  };
  input.onkeydown = (ev) => {
    ev.stopPropagation();
    if (ev.isComposing) return; // Enter picks a candidate while typing Chinese
    if (ev.key === "Enter") end(true);
    if (ev.key === "Escape") end(false);
  };
  input.onblur = () => end(true);
}

// XHR because fetch cannot report upload progress.
function put(url, file, signal, onprogress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("PUT", url);
    xhr.upload.onprogress = (e) => { if (e.total) onprogress(Math.floor(e.loaded / e.total * 100)); };
    xhr.onload = () => resolve(xhr.status);
    xhr.onerror = () => reject(new Error("連線中斷"));
    xhr.onabort = () => reject(new Error("已取消"));
    signal.addEventListener("abort", () => xhr.abort());
    xhr.send(file);
  });
}

async function upload(files, dir = cwd) {
  if (uploading) return toast("請等目前的上傳完成");
  const { signal } = uploading = new AbortController();
  // The server drops what it has of a cancelled file.
  const progress = (text, percent) => {
    $("upload-name").textContent = $("upload-name").title = text;
    $("upload-progress").value = percent;
    $("uploads").hidden = false;
  };
  const failed = [];
  let ok = 0;
  try {
    const existing = new Set((await list(dir)).entries.map((e) => e.name));
    for (const [i, file] of files.entries()) {
      if (signal.aborted) break;
      const replace = existing.has(file.name);
      if (replace && !confirm("「" + file.name + "」已存在，要覆蓋嗎？")) continue;
      const label = "上傳中 " + (i + 1) + "/" + files.length + "：" + file.name;
      progress(label, 0);
      try {
        const url = "api/file?path=" + enc(join(dir, file.name)) + (replace ? "&overwrite=1" : "");
        check(await put(url, file, signal, (percent) => progress(label, percent)));
        ok++;
      } catch (e) {
        if (signal.aborted) break;
        failed.push(file.name + "（" + e.message + "）");
        if ($("app").hidden) break;
      }
    }
  } catch (e) {
    failed.push(e.message);
  } finally {
    uploading = null;
    $("uploads").hidden = true;
  }
  if (signal.aborted) await new Promise((r) => setTimeout(r, 300)); // for the server to clean up
  await refresh();
  let result = ok || !signal.aborted ? "已上傳 " + ok + " 個檔案" : "沒有上傳任何檔案";
  if (signal.aborted) result = "已取消上傳，" + result;
  toast(result + (failed.length ? "；失敗：" + failed.join("、") : ""));
}

$("upload-cancel").onclick = () => uploading?.abort();

// --- menu ---

function showMenu(x, y) {
  const items = chosen();
  const one = items.length === 1;
  const files = items.filter((e) => !e.dir);
  const rows = [];
  if (items.length) {
    if (one) rows.push(["打開", () => open(items[0])]);
    if (one && found) rows.push(["顯示所在資料夾", () => showInFolder(items[0])]);
    if (files.length && files.length === items.length) rows.push(["下載", () => download(files)]);
    if (!readOnly) {
      rows.push(null);
      if (one) rows.push(["重新命名", rename]);
      rows.push(["移動到…", askMove], ["刪除…", remove]);
    }
  } else {
    if (!readOnly) rows.push(["新增資料夾", mkdir], ["上傳檔案…", () => $("picker").click()], null);
    rows.push(["重新整理", refresh]);
  }
  const menu = $("menu");
  menu.replaceChildren(...rows.filter((r, i) => r || i).map((r) => {
    if (!r) return el("hr");
    const b = el("button", { textContent: r[0], onclick: () => { hideMenu(); r[1](); } });
    b.setAttribute("role", "menuitem");
    return b;
  }));
  menu.hidden = false;
  menu.style.left = Math.max(4, Math.min(x, innerWidth - menu.offsetWidth - 4)) + "px";
  menu.style.top = Math.max(4, Math.min(y, innerHeight - menu.offsetHeight - 4)) + "px";
  menu.querySelector("button").focus({ focusVisible: false });
}

function hideMenu() {
  if ($("menu").hidden) return;
  $("menu").hidden = true;
  $("files").focus({ preventScroll: true });
}

$("menu").onkeydown = (e) => {
  e.stopPropagation();
  const buttons = [...$("menu").querySelectorAll("button")];
  const step = { ArrowDown: 1, ArrowUp: -1 }[e.key];
  if (e.key === "Escape" || e.key === "Tab") {
    e.preventDefault();
    hideMenu();
  } else if (step) {
    e.preventDefault();
    buttons.at((buttons.indexOf(document.activeElement) + step) % buttons.length).focus();
  }
};
addEventListener("pointerdown", (e) => {
  touch = e.pointerType === "touch";
  if (!$("menu").contains(e.target)) hideMenu();
}, true);
addEventListener("blur", hideMenu);

// --- mouse, touch and keyboard ---

const files = $("files");
const nameAt = (e) => e.target.closest(".item")?.dataset.name;
const inInput = (e) => e.target.closest("input");

files.onmousedown = (e) => {
  if (inInput(e) || e.button !== 0 || touch) return;
  const name = nameAt(e);
  if (name === undefined) {
    if (!e.shiftKey && !e.metaKey && !e.ctrlKey) clearSelection();
  } else if (e.shiftKey || e.metaKey || e.ctrlKey) {
    select(name, { range: e.shiftKey, toggle: e.metaKey || e.ctrlKey });
  } else if (!selected.has(name)) {
    select(name);
  }
};
files.onclick = (e) => {
  const name = nameAt(e);
  if (inInput(e) || name === undefined) return;
  if (e.target.closest(".item-more")) {
    select(name);
    const box = e.target.closest(".item-more").getBoundingClientRect();
    showMenu(box.right, box.bottom);
  } else if (touch) {
    open(shown.find((x) => x.name === name));
  } else if (!e.shiftKey && !e.metaKey && !e.ctrlKey && selected.size > 1) {
    select(name); // several stay selected until here, so that they can be dragged
  }
};
files.ondblclick = (e) => {
  const name = nameAt(e);
  if (name === undefined || inInput(e) || touch) return;
  open(shown.find((x) => x.name === name));
};
files.oncontextmenu = (e) => {
  if (inInput(e)) return;
  e.preventDefault();
  const name = nameAt(e);
  if (name === undefined) clearSelection();
  else if (!selected.has(name)) select(name);
  showMenu(e.clientX, e.clientY);
};

files.onkeydown = (e) => {
  if (inInput(e)) return;
  const command = isMac ? e.metaKey : e.ctrlKey;
  const columns = view === "icons" ? getComputedStyle(files).gridTemplateColumns.split(" ").length : 1;
  const one = chosen().length === 1 ? chosen()[0] : null;
  const key = e.key;
  if (command && key === "ArrowUp") {
    if (cwd) location.hash = hashFor(parent(cwd));
  } else if (command && (key === "ArrowDown" || key.toLowerCase() === "o")) {
    if (one) open(one);
  } else if (command && key.toLowerCase() === "a") {
    selected = new Set(shown.map((x) => x.name));
    renderSelection();
  } else if (key === "ArrowDown" || key === "ArrowUp") {
    moveCursor(key === "ArrowDown" ? columns : -columns, e.shiftKey);
  } else if ((key === "ArrowLeft" || key === "ArrowRight") && view === "icons" && !command && !e.altKey) {
    moveCursor(key === "ArrowRight" ? 1 : -1, e.shiftKey);
  } else if (key === "F2" || (key === "Enter" && isMac)) {
    rename();
  } else if (key === "Enter") {
    if (one) open(one);
  } else if (key === "Delete" || (command && key === "Backspace")) {
    remove();
  } else if (key === "Escape") {
    clearSelection();
  } else {
    return;
  }
  e.preventDefault();
};

// --- drag and drop ---

files.ondragstart = (e) => {
  const name = nameAt(e);
  if (name === undefined || readOnly || renaming) return e.preventDefault();
  if (!selected.has(name)) select(name);
  dragged = chosenPaths();
  e.dataTransfer.setData("text/plain", dragged.map(base).join("\n"));
  e.dataTransfer.effectAllowed = "move";
  if (dragged.length > 1) {
    const label = el("div", { id: "toast", textContent: dragged.length + " 個項目" });
    label.style.bottom = "auto";
    label.style.top = "-99px";
    document.body.append(label);
    e.dataTransfer.setDragImage(label, 0, 0);
    setTimeout(() => label.remove());
  }
  files.querySelectorAll(".selected").forEach((n) => n.classList.add("dragging"));
};
files.ondragend = () => {
  dragged = null;
  files.querySelectorAll(".dragging").forEach((n) => n.classList.remove("dragging"));
};

const hasFiles = (e) => dragged === null && !readOnly && e.dataTransfer.types.includes("Files");

function droppedFiles(e) {
  const items = [...e.dataTransfer.items].filter((i) => i.kind === "file");
  if (items.some((i) => i.webkitGetAsEntry()?.isDirectory)) {
    toast("不支援拖曳整個資料夾上傳");
    return [];
  }
  return [...e.dataTransfer.files];
}

// Lets a folder, a place or a breadcrumb receive items or files to upload.
function dropTarget(node, dir) {
  const allowed = (e) => hasFiles(e) || (dragged !== null &&
    dragged.every((p) => p !== dir && !dir.startsWith(p + "/") && parent(p) !== dir));
  node.addEventListener("dragover", (e) => {
    if (!allowed(e)) return;
    e.preventDefault();
    e.stopPropagation();
    e.dataTransfer.dropEffect = dragged ? "move" : "copy";
    node.classList.add("target");
    files.classList.remove("drop");
  });
  node.addEventListener("dragleave", (e) => {
    if (!node.contains(e.relatedTarget)) node.classList.remove("target");
  });
  node.addEventListener("drop", (e) => {
    node.classList.remove("target");
    if (!allowed(e)) return;
    e.preventDefault();
    e.stopPropagation();
    if (dragged) {
      moveTo(dragged, dir);
      dragged = null; // the row is replaced before its dragend can be relied on
    } else {
      const dropped = droppedFiles(e);
      if (dropped.length) upload(dropped, dir);
    }
  });
  return node;
}

addEventListener("dragover", (e) => {
  if (dragged !== null || !e.dataTransfer.types.includes("Files")) return;
  e.preventDefault(); // a missed drop must not leave the page
  if (hasFiles(e) && !$("app").hidden) files.classList.add("drop");
});
addEventListener("dragleave", (e) => { if (!e.relatedTarget) files.classList.remove("drop"); });
addEventListener("drop", (e) => {
  files.classList.remove("drop");
  if (dragged !== null || !e.dataTransfer.types.includes("Files")) return;
  e.preventDefault();
  if (!hasFiles(e) || $("app").hidden) return;
  const dropped = droppedFiles(e);
  if (dropped.length) upload(dropped);
});

// --- accounts ---

// The dialog shows one of these at a time.
const accountViews = ["account-list", "account-form", "reset-form", "token-box"];
let accountList = [];
let resetting = null; // the account whose password is being reset

function accountStatus(text, failed = false) {
  $("account-status").textContent = text;
  $("account-status").classList.toggle("failed", failed);
}

function clearAccountForms() {
  $("account-form").reset();
  $("reset-form").reset();
  $("token-text").value = "";
  document.querySelectorAll("[data-reveal]").forEach((button) => reveal(button, false));
  accessChosen = false;
  updateAccountForm();
}

function showAccountView(view, title, focus = "accounts-title") {
  for (const id of accountViews) $(id).hidden = id !== view;
  const isList = view === "account-list";
  $("accounts-back").hidden = isList;
  $("account-add").hidden = !isList;
  $("accounts-title").textContent = title;
  accountStatus("");
  $(focus).focus();
}

function showAccountList(status = "") {
  clearAccountForms();
  showAccountView("account-list", "帳號");
  accountStatus(status);
}

const homeLabel = (home) => (home === "." ? "全部檔案" : home);

function accountRow(a) {
  const access = el("select", { ariaLabel: a.name + " 的權限" },
    el("option", { value: "write", textContent: "可寫" }), el("option", { value: "read", textContent: "唯讀" }));
  access.value = a.readOnly ? "read" : "write";
  access.onchange = async () => {
    const readOnly = access.value === "read";
    access.disabled = true;
    const res = await account("PATCH", "accounts?name=" + enc(a.name), { readOnly });
    access.disabled = false;
    if (res) {
      a.readOnly = readOnly;
      accountStatus(a.name + " 已改為" + (readOnly ? "唯讀" : "可寫"));
    } else {
      access.value = a.readOnly ? "read" : "write";
    }
    access.focus();
  };
  const remove = async () => {
    if (!confirm("要刪除帳號 " + a.name + " 嗎？它會立即失效，檔案會保留。")) return;
    if (await account("DELETE", "accounts?name=" + enc(a.name))) reloadAccounts("已刪除 " + a.name);
  };
  return el("li", {},
    icon(a.service ? "key" : "people", "line"),
    el("div", { className: "about" }, el("strong", { textContent: a.name }),
      el("small", { textContent: (a.service ? "服務帳號" : "一般帳號") + "・" + homeLabel(a.home) })),
    el("div", { className: "actions" }, access,
      el("button", { textContent: a.service ? "重發 token" : "重設密碼", onclick: () => reset(a) }),
      el("button", { className: "failed", textContent: "刪除", onclick: remove })));
}

async function loadAccounts() {
  accountList = await (await api("GET", "accounts")).json();
  $("account-list").replaceChildren(
    el("li", {}, icon("people", "line"), el("div", { className: "about" }, el("strong", { textContent: "admin" }),
      el("small", { textContent: "管理員・全部檔案" }))),
    ...accountList.map(accountRow));
}

async function reloadAccounts(status) {
  showAccountList(status);
  try {
    await loadAccounts();
  } catch (e) {
    accountStatus(e.message, true);
  }
}

// Runs one change. Resolves to the response or null.
async function account(method, url, body) {
  accountStatus("");
  try {
    return await api(method, url, body);
  } catch (e) {
    accountStatus(e.message, true);
    return null;
  }
}

function showToken(a, token, title) {
  showAccountView("token-box", title);
  $("token-access").textContent = "可以使用：" + homeLabel(a.home) + "（" +
    (a.readOnly ? "唯讀，AI 不能新增或修改檔案" : "可寫") + "）";
  $("token-url").value = new URL("mcp", location.href.split("#")[0]).href;
  $("token-text").value = token;
}

document.querySelectorAll("[data-copy]").forEach((button) => {
  button.onclick = async () => {
    const input = $(button.dataset.copy);
    input.select();
    try {
      await navigator.clipboard.writeText(input.value);
    } catch { // only available over HTTPS and on localhost
      if (!document.execCommand("copy")) return accountStatus("無法自動複製，請手動複製", true);
    }
    accountStatus("已複製");
  };
});

function reveal(button, show) {
  $(button.dataset.reveal).type = show ? "text" : "password";
  button.textContent = show ? "隱藏" : "顯示";
}
document.querySelectorAll("[data-reveal]").forEach((button) => {
  button.onclick = () => reveal(button, $(button.dataset.reveal).type === "password");
});

async function reset(a) {
  if (!a.service) {
    resetting = a;
    showAccountView("reset-form", "重設 " + a.name + " 的密碼", "reset-password");
    return;
  }
  if (!confirm("要重發 " + a.name + " 的 token 嗎？舊的會立即失效。")) return;
  const res = await account("POST", "accounts/reset?name=" + enc(a.name), {});
  if (res) showToken(a, (await res.json()).token, a.name + " 的新 token");
}

$("reset-form").onsubmit = async (e) => {
  e.preventDefault();
  const { name } = resetting;
  const button = e.submitter;
  button.disabled = true;
  const res = await account("POST", "accounts/reset?name=" + enc(name), { password: $("reset-password").value });
  button.disabled = false;
  if (res) showAccountList("已重設 " + name + " 的密碼");
};

const fields = $("account-form").elements;
let accessChosen = false; // until then, the access follows the kind of account

function updateAccountForm() {
  const service = fields.kind.value === "service";
  if (!accessChosen) fields.access.value = service ? "read" : "write";
  $("new-password-row").hidden = $("new-password").disabled = service;
  $("new-home-row").hidden = $("new-home").disabled = fields.scope.value === "all";
  $("write-hint").textContent = service ? "AI 可以新增、覆蓋和移動檔案；程式用 API 還能刪除" : "可以上傳、移動和刪除檔案";
  $("read-hint").textContent = service ? "AI 只能查看和讀取檔案" : "只能查看和下載檔案";
}

$("account-form").onchange = (e) => {
  if (e.target.name === "access") accessChosen = true;
  updateAccountForm();
};

$("account-form").onsubmit = async (e) => {
  e.preventDefault();
  const name = $("new-name").value;
  if (name === "admin" || accountList.some((a) => a.name === name)) {
    accountStatus("已經有帳號叫 " + name + "，請換一個名稱", true);
    $("new-name").focus();
    return;
  }
  const service = fields.kind.value === "service";
  const a = {
    name, service, home: fields.scope.value === "all" ? "." : $("new-home").value.trim(),
    readOnly: fields.access.value === "read",
  };
  const button = e.submitter;
  button.disabled = true;
  const res = await account("POST", "accounts", { ...a, password: service ? "" : $("new-password").value });
  button.disabled = false;
  if (!res) return;
  const { token } = await res.json();
  await reloadAccounts("已新增 " + name);
  if (token) showToken(a, token, "已新增 " + name);
};

$("account-add").onclick = async () => {
  clearAccountForms();
  showAccountView("account-form", "新增帳號", "new-name");
  try {
    const folders = (await list("")).entries.filter((e) => e.dir).map((e) => e.name);
    $("home-options").replaceChildren(...folders.map((value) => el("option", { value })));
  } catch { /* only suggestions */ }
};

$("manage").onclick = () => {
  $("accounts").showModal();
  reloadAccounts();
};
$("accounts-back").onclick = $("token-done").onclick = () => showAccountList();
$("accounts-close").onclick = () => $("accounts").close();
$("accounts").oncancel = (e) => { // Esc goes back to the list first
  if (!$("account-list").hidden) return;
  e.preventDefault();
  showAccountList();
};
$("accounts").onclose = () => { clearAccountForms(); refresh(); };

// --- backup ---

const backupStatus = (text) => { $("backup-status").textContent = text; };

const reasons = {
  "permission denied": "沒有權限", "not found": "找不到檔案或資料夾", "already exists": "同名的項目已存在",
  "read-only account": "帳號是唯讀", "operation failed": "操作失敗", "more failures": "短時間內次數過多，合併成一筆",
  "wrong account or password": "帳號或密碼錯誤", "wrong token": "token 無效", "password too short": "密碼太短",
  "invalid account name": "帳號名稱不正確", "interrupted": "備份途中 hako 被中斷",
  "cannot move a folder into itself": "不能移到自己裡面", "not allowed on the top folder": "不能對最上層這樣做",
  "not a regular file": "不是一般檔案", "upload cancelled or cut off": "上傳取消或中斷",
  "the backup folder must not be inside HAKO_ROOT": "備份資料夾不能放在 HAKO_DATA 裡面",
};
function reason(text) {
  if (reasons[text]) return reasons[text];
  if (text.includes("no space left")) return "備份位置的空間不足";
  if (text.includes("permission denied")) return "沒有權限（" + text + "）";
  if (text.includes("no such file")) return "找不到備份資料夾（" + text + "）";
  return text;
}

async function loadBackup() {
  const b = await (await api("GET", "backup")).json();
  const failed = b.automatic && !b.running && b.last.error !== "";
  $("backup-alert").hidden = !failed;
  const box = $("auto-backup");
  if (!b.automatic) {
    box.replaceChildren(el("p", { textContent: "未啟用。在 .env 設定 HAKO_BACKUP_AT 就會每天自動備份，步驟在 README。" }));
    return b;
  }
  const row = (name, text, bad) => [el("dt", { textContent: name }), el("dd", { textContent: text, className: bad ? "failed" : "" })];
  const time = (t) => formatTime(Date.parse(t));
  const never = b.last.succeeded.startsWith("0001");
  box.replaceChildren(
    ...row("上次成功", never ? "還沒有" : time(b.last.succeeded) + "，" + formatSize(b.last.size)),
    ...(b.running ? row("目前", "正在備份…") : []),
    ...(failed ? row("上次失敗", time(b.last.started) + "：" + reason(b.last.error), true) : []),
    ...(b.running ? [] : row("下次", Date.parse(b.next) <= Date.now() + 1000 ? "即將開始" : time(b.next))),
    ...row("保留", b.folderOK ? "最近 " + b.keep + " 份，目前有 " + b.files + " 份" : "無法讀取備份資料夾", !b.folderOK));
  return b;
}

$("open-backup").onclick = async () => {
  backupStatus("");
  $("backup").showModal();
  try {
    await loadBackup();
  } catch (e) {
    backupStatus(e.message);
  }
};
$("backup-close").onclick = () => $("backup").close();
$("backup").onclose = () => $("backup-form").reset();
$("backup-form").onsubmit = async (e) => {
  e.preventDefault();
  if ($("passphrase").value !== $("passphrase2").value) return backupStatus("兩次輸入的密語不同");
  try { // also checks that the session is still valid
    if ((await loadBackup()).busy) return backupStatus("有備份正在進行，請等它完成再試。");
  } catch (err) {
    return backupStatus(err.message);
  }
  // A plain form post streams to disk; fetch would hold it all in memory.
  $("backup-form").submit();
  $("backup-form").reset();
  backupStatus("已開始備份，請等瀏覽器顯示下載完成。");
};

// --- audit log ---

const actions = {
  "session.login": "登入", "session.logout": "登出", "session.token": "使用 token",
  "file.view": "讀取", "file.download": "下載", "file.upload": "上傳", "file.overwrite": "覆蓋",
  "file.mkdir": "新增資料夾", "file.move": "移動／改名", "file.delete": "刪除",
  "account.create": "新增帳號", "account.readonly": "改為唯讀", "account.writable": "改為可寫",
  "account.reset": "重設密碼或 token", "account.delete": "刪除帳號",
  "backup.download": "下載備份", "backup.auto": "自動備份", "backup.backup": "指令備份", "backup.restore": "還原備份",
};
const vias = { web: "網頁", api: "API", mcp: "MCP", command: "指令", system: "系統" };
const auditTime = new Intl.DateTimeFormat("zh-TW", { dateStyle: "short", timeStyle: "medium", hour12: false });
let auditQuery = {};   // of the rows shown
let auditLast = null;  // the last row shown
let auditRequest = 0;
let auditTimer;

function auditRow(e) {
  const action = el("td", { textContent: actions[e.action] || e.action });
  if (e.count) action.append(" ×" + e.count.toLocaleString());
  if (e.error) action.append(el("small", { className: "failed", textContent: "失敗" }));
  const target = el("td", { textContent: e.target === "." ? "所有檔案" : e.target || "" });
  if (e.to) target.append(" → " + e.to);
  if (e.error) target.append(el("small", { className: "failed", textContent: reason(e.error) }));
  const user = el("td", {}, e.user ? el("button", {
    type: "button", textContent: e.user, title: "只看 " + e.user,
    onclick: () => { $("audit-user").value = e.user; loadAudit(); },
  }) : "–", el("small", { textContent: [vias[e.via] || e.via, e.ip].filter(Boolean).join("・") }));
  return el("tr", {}, el("td", { textContent: auditTime.format(new Date(e.time)) }), user, action, target);
}

const kindGroups = { session: "登入", file: "檔案", account: "帳號管理", backup: "備份" };
$("audit-kind").append(...Object.entries(kindGroups).map(([id, label]) => el("optgroup", { label },
  el("option", { value: id, textContent: "所有" + label + "動作" }),
  ...Object.entries(actions).filter(([a]) => a.startsWith(id + ".")).map(([value, textContent]) => el("option", { value, textContent })))));
$("audit-via").append(...Object.entries(vias).map(([value, textContent]) => el("option", { value, textContent })));

// The chosen time range as [from, to] for the server; "" = open.
function auditRange() {
  const range = $("audit-range").value;
  const iso = (id, add) => ($(id).value ? new Date(Date.parse($(id).value) + add).toISOString() : "");
  if (range === "custom") return [iso("audit-from", 0), iso("audit-to", 60000)]; // including the last minute
  return [range ? new Date(Date.now() - range * 3600000).toISOString() : "", ""];
}

async function loadAudit(more = false) {
  clearTimeout(auditTimer);
  const request = ++auditRequest;
  if (!more) {
    const [from, to] = auditRange();
    const [sort, order] = $("audit-sort").value.split(" ");
    $("audit-custom").hidden = $("audit-range").value !== "custom";
    document.querySelectorAll("#audit th").forEach((th) => {
      if (th.firstElementChild.dataset.sort === sort) th.setAttribute("aria-sort", order === "asc" ? "ascending" : "descending");
      else th.removeAttribute("aria-sort");
    });
    auditQuery = {
      from, to, sort, order, kind: $("audit-kind").value, user: $("audit-user").value.trim(), via: $("audit-via").value,
      text: $("audit-text").value.trim(), failed: $("audit-failed").checked ? "1" : "",
    };
  }
  const query = new URLSearchParams(auditQuery);
  if (more) {
    query.set("after", auditLast.time);
    query.set("afterValue", auditLast[auditQuery.sort] || "");
  }
  let data;
  try {
    data = await (await api("GET", "audit?" + query)).json();
  } catch (e) {
    if (request === auditRequest) $("audit-status").textContent = e.message;
    return;
  }
  if (request !== auditRequest) return; // the filter has changed
  if (!more) {
    $("audit-rows").replaceChildren();
    $("audit-scroll").scrollTop = 0;
  }
  $("audit-rows").append(...data.events.map(auditRow));
  if (data.events.length) auditLast = data.events.at(-1);
  $("audit-more").hidden = !data.more;
  const n = $("audit-rows").children.length;
  $("audit-status").textContent = n ? "顯示 " + n.toLocaleString() + " 筆" + (data.more ? "，還有更多" : "") : "沒有符合的紀錄";
}

$("open-audit").onclick = async () => {
  $("audit").showModal(); // with the filters used last
  loadAudit();
  try {
    const list = await (await api("GET", "accounts")).json();
    $("audit-users").replaceChildren(...["admin", ...list.map((a) => a.name)].map((value) => el("option", { value })));
  } catch { /* only suggestions */ }
};
$("audit-form").onsubmit = (e) => { e.preventDefault(); loadAudit(); };
$("audit-form").oninput = (e) => {
  const typed = e.target.matches("input:not([type=checkbox])");
  clearTimeout(auditTimer);
  if (typed) auditTimer = setTimeout(loadAudit, 300);
  else loadAudit();
};
$("audit-clear").onclick = () => { $("audit-form").reset(); loadAudit(); };
document.querySelectorAll("#audit th button").forEach((b) => {
  b.onclick = () => {
    const [sort, order] = $("audit-sort").value.split(" ");
    const first = b.dataset.sort === "time" ? "desc" : "asc";
    $("audit-sort").value = b.dataset.sort + " " + (sort !== b.dataset.sort ? first : order === "asc" ? "desc" : "asc");
    loadAudit();
  };
});
$("audit-more").onclick = () => loadAudit(true);
$("audit-close").onclick = () => $("audit").close();

// --- toolbar ---

function setView(v) {
  view = v;
  remember("view", v);
  render();
}
$("view-icons").onclick = () => setView("icons");
$("view-list").onclick = () => setView("list");
document.querySelectorAll("#columns button").forEach((b) => {
  b.onclick = () => {
    descending = sort === b.dataset.sort ? !descending : b.dataset.sort === "mtime" || b.dataset.sort === "size";
    sort = b.dataset.sort;
    remember("sort", sort);
    remember("descending", descending ? "1" : "");
    render();
  };
});
$("filter").oninput = (e) => { if (!e.isComposing) searchSoon(); }; // not while choosing Chinese characters
$("filter").addEventListener("compositionend", searchSoon);
$("search-all").onclick = () => {
  nextQuery = $("filter").value;
  location.hash = "#/";
};
$("filter").onkeydown = (e) => {
  if (e.key === "ArrowDown") { e.preventDefault(); files.focus(); moveCursor(0); }
};
$("mkdir").onclick = mkdir;
$("upload").onclick = () => $("picker").click();
$("picker").onchange = () => {
  const picked = [...$("picker").files];
  $("picker").value = "";
  if (picked.length) upload(picked);
};
$("more").onclick = () => {
  const box = $("more").getBoundingClientRect();
  showMenu(box.left, box.bottom + 4);
};
const narrow = matchMedia("(max-width: 46rem)");
$("toggle-sidebar").onclick = () => $("app").classList.toggle(narrow.matches ? "show-sidebar" : "no-sidebar");
$("shade").onclick = () => $("app").classList.remove("show-sidebar");

// The browser does not say whether going back stays inside hako, so each
// history entry is numbered.
let position = history.state?.position ?? 0;
let last = position;
history.replaceState({ position }, "");
function navigated() {
  if (history.state?.position === undefined) {
    last = ++position;
    history.replaceState({ position }, "");
  } else {
    position = history.state.position;
  }
  $("back").disabled = position === 0;
  $("forward").disabled = position >= last;
  $("app").classList.remove("show-sidebar");
}
$("back").onclick = () => history.back();
$("forward").onclick = () => history.forward();
addEventListener("hashchange", () => { navigated(); load(); });

// --- session ---

$("login").onsubmit = async (ev) => {
  ev.preventDefault();
  const message = $("login-error");
  message.textContent = "";
  try {
    const res = await fetch("api/login", {
      method: "POST",
      body: JSON.stringify({ user: $("user").value.trim(), password: $("password").value }),
    });
    if (res.status === 401) throw new Error("帳號或密碼錯誤");
    check(res.status);
  } catch (e) {
    message.textContent = e instanceof TypeError ? "無法連線到伺服器" : e.message;
    return;
  }
  $("password").value = "";
  start();
};
$("logout").onclick = async () => {
  try {
    await api("POST", "logout");
    showLogin();
  } catch (e) {
    toast(e.message);
  }
};
addEventListener("beforeunload", (e) => { if (uploading) e.preventDefault(); });

async function start() {
  $("login").hidden = true;
  $("app").hidden = false;
  navigated();
  await refresh();
  if (!$("app").hidden) files.focus({ preventScroll: true });
}
start();
