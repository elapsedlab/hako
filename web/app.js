"use strict";

const $ = (id) => document.getElementById(id);
const enc = encodeURIComponent;
let cwd = "";
let entries = [];
let uploading = false;

const errors = {
  403: "沒有權限", 404: "找不到檔案或資料夾", 409: "同名的項目已存在",
  429: "嘗試次數過多，請稍後再試",
};

function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children);
  return node;
}

const join = (dir, name) => (dir ? dir + "/" + name : name);
const status = (text) => { $("status").textContent = text; };
const hashFor = (path) => "#/" + path.split("/").map(enc).join("/");

function showLogin() {
  $("app").hidden = true;
  $("login").hidden = false;
  $("password").focus();
}

function check(code) {
  if (code >= 200 && code < 300) return;
  if (code === 401) {
    showLogin();
    throw new Error("請重新登入");
  }
  throw new Error(errors[code] || "操作失敗（" + code + "）");
}

async function api(method, url) {
  let res;
  try {
    res = await fetch("api/" + url, { method });
  } catch {
    throw new Error("無法連線到伺服器");
  }
  check(res.status);
  return res;
}

// --- listing ---

function formatSize(n) {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return (i && n < 10 ? n.toFixed(1) : Math.round(n)) + " " + units[i];
}

async function load() {
  let path;
  try {
    path = location.hash.replace(/^#\/?/, "").split("/").filter(Boolean).map(decodeURIComponent).join("/");
  } catch {
    path = "";
  }
  cwd = path;
  let data;
  try {
    data = await (await api("GET", "list?path=" + enc(path))).json();
  } catch (e) {
    if (path !== cwd) return;
    entries = [];
    render(true);
    status(e.message);
    return;
  }
  if (path !== cwd) return; // the user has moved on
  entries = data.entries.sort((a, b) =>
    b.dir - a.dir || a.name.localeCompare(b.name, undefined, { numeric: true }));
  render(data.readOnly);
}

function render(readOnly) {
  const crumbs = [el("a", { href: "#/", textContent: "hako" })];
  const parts = cwd ? cwd.split("/") : [];
  parts.forEach((part, i) => {
    crumbs.push(" / ", el("a", { href: hashFor(parts.slice(0, i + 1).join("/")), textContent: part }));
  });
  $("crumbs").replaceChildren(...crumbs);
  document.querySelectorAll(".write").forEach((b) => { b.hidden = readOnly; });

  $("rows").replaceChildren(...entries.map((e) => {
    const path = join(cwd, e.name);
    const file = "api/file?path=" + enc(path);
    const link = e.dir
      ? el("a", { href: hashFor(path), textContent: e.name + "/" })
      : el("a", { href: file, target: "_blank", rel: "noopener", textContent: e.name });
    const ops = el("td", { className: "ops" });
    if (!e.dir) ops.append(el("a", { href: file + "&dl=1", textContent: "下載" }));
    if (!readOnly) {
      ops.append(
        el("button", { textContent: "改名", onclick: () => rename(path) }),
        el("button", { textContent: "刪除", onclick: () => remove(path, e) }));
    }
    return el("tr", {},
      el("td", { className: e.dir ? "dir" : "" }, link),
      el("td", { className: "size", textContent: e.dir ? "" : formatSize(e.size) }),
      el("td", { className: "time", textContent: e.mtime ? new Date(e.mtime).toLocaleString() : "" }),
      ops);
  }));
  $("empty").hidden = entries.length > 0;
}

// --- actions ---

async function act(method, url, done) {
  try {
    await api(method, url);
    status(done);
  } catch (e) {
    status(e.message);
  }
  if (!$("app").hidden) await load();
}

function mkdir() {
  const name = prompt("資料夾名稱");
  if (name) act("POST", "mkdir?path=" + enc(join(cwd, name)), "已新增 " + name);
}

function rename(path) {
  const to = prompt("新的路徑（修改資料夾部分即可移動）", path);
  if (to && to !== path) act("POST", "move?from=" + enc(path) + "&to=" + enc(to), "已改為 " + to);
}

function remove(path, e) {
  const what = e.dir ? "資料夾「" + e.name + "」和裡面的所有內容" : "「" + e.name + "」";
  if (confirm("要永久刪除" + what + "嗎？無法復原。")) {
    act("DELETE", "file?path=" + enc(path), "已刪除 " + e.name);
  }
}

// XHR because fetch cannot report upload progress.
function put(url, file, onprogress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("PUT", url);
    xhr.upload.onprogress = (e) => { if (e.total) onprogress(Math.floor(e.loaded / e.total * 100)); };
    xhr.onload = () => resolve(xhr.status);
    xhr.onerror = () => reject(new Error("連線中斷"));
    xhr.send(file);
  });
}

async function upload(files) {
  if (uploading) return status("請等目前的上傳完成");
  uploading = true;
  const dir = cwd;
  const existing = new Set(entries.map((e) => e.name));
  const failed = [];
  let ok = 0;
  try {
    for (const [i, file] of files.entries()) {
      const replace = existing.has(file.name);
      if (replace && !confirm("「" + file.name + "」已存在，要覆蓋嗎？")) continue;
      const label = "上傳中 " + (i + 1) + "/" + files.length + "：" + file.name + " ";
      status(label);
      try {
        const url = "api/file?path=" + enc(join(dir, file.name)) + (replace ? "&overwrite=1" : "");
        check(await put(url, file, (p) => status(label + p + "%")));
        ok++;
      } catch (e) {
        failed.push(file.name + "（" + e.message + "）");
        if ($("app").hidden) break;
      }
    }
  } finally {
    uploading = false;
  }
  if (!$("app").hidden) await load();
  status("已上傳 " + ok + " 個檔案" + (failed.length ? "；失敗：" + failed.join("、") : ""));
}

// --- events ---

$("login").onsubmit = async (ev) => {
  ev.preventDefault();
  const message = $("login-error");
  message.textContent = "";
  try {
    const res = await fetch("api/login", { method: "POST", body: $("password").value });
    if (res.status === 401) throw new Error("密碼錯誤");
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
    status(e.message);
  }
};
$("mkdir").onclick = mkdir;
$("upload").onclick = () => $("picker").click();
$("picker").onchange = () => {
  const files = [...$("picker").files];
  $("picker").value = "";
  if (files.length) upload(files);
};

addEventListener("dragover", (e) => { e.preventDefault(); $("app").classList.add("drop"); });
addEventListener("dragleave", (e) => { if (!e.relatedTarget) $("app").classList.remove("drop"); });
addEventListener("drop", (e) => {
  e.preventDefault();
  $("app").classList.remove("drop");
  if ($("app").hidden || $("upload").hidden) return;
  const items = [...e.dataTransfer.items].filter((i) => i.kind === "file");
  if (items.some((i) => i.webkitGetAsEntry()?.isDirectory)) return status("不支援拖曳整個資料夾");
  const files = [...e.dataTransfer.files];
  if (files.length) upload(files);
});
addEventListener("hashchange", () => { status(""); load(); });
addEventListener("beforeunload", (e) => { if (uploading) e.preventDefault(); });

function start() {
  $("login").hidden = true;
  $("app").hidden = false;
  status("");
  load();
}
start();
