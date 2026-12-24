"use strict";

const $ = (id) => document.getElementById(id);
const enc = encodeURIComponent;
let cwd = "";
let entries = [];
let uploading = false;
let dragged = null; // path of the row being dragged

const errors = {
  400: "內容不正確", 403: "沒有權限", 404: "找不到檔案或資料夾", 409: "同名的項目已存在",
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
  $("accounts").close();
  $("backup").close();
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

async function api(method, url, body) {
  let res;
  try {
    res = await fetch("api/" + url, { method, body: body && JSON.stringify(body) });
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
  $("manage").hidden = $("open-backup").hidden = !data.admin;
  $("logout").title = "目前帳號：" + data.user;
  render(data.readOnly);
}

async function loadStorage() {
  let s;
  try {
    s = await (await api("GET", "storage")).json();
  } catch {
    $("storage").hidden = true;
    return;
  }
  let text = "這裡有 " + s.files.toLocaleString() + " 個檔案、" + s.folders.toLocaleString() +
    " 個資料夾，共 " + formatSize(s.filesSize) + "。";
  $("disk").hidden = !s.diskTotal;
  if (s.diskTotal) {
    const used = s.diskTotal - s.diskFree;
    $("disk").value = used / s.diskTotal;
    text += "磁碟已用 " + formatSize(used) + "，剩餘 " + formatSize(s.diskFree) +
      "（共 " + formatSize(s.diskTotal) + "）。";
  }
  $("storage-text").textContent = text;
  $("storage").hidden = false;
}

// Lets a folder row or a breadcrumb receive a dragged row.
function dropTarget(node, dir) {
  const allowed = () => dragged !== null && dragged !== dir && !dir.startsWith(dragged + "/") &&
    dragged.split("/").slice(0, -1).join("/") !== dir;
  node.addEventListener("dragover", (e) => {
    if (!allowed()) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = "move";
    node.classList.add("target");
  });
  node.addEventListener("dragleave", (e) => {
    if (!node.contains(e.relatedTarget)) node.classList.remove("target");
  });
  node.addEventListener("drop", (e) => {
    node.classList.remove("target");
    if (!allowed()) return;
    e.preventDefault();
    e.stopPropagation();
    const name = dragged.split("/").pop();
    act("POST", "move?from=" + enc(dragged) + "&to=" + enc(join(dir, name)),
      "已將 " + name + " 移到 " + (dir || "最上層"));
    dragged = null; // the row is replaced before its dragend can be relied on
  });
  return node;
}

function render(readOnly) {
  const crumbs = [dropTarget(el("a", { href: "#/", textContent: "hako" }), "")];
  const parts = cwd ? cwd.split("/") : [];
  parts.forEach((part, i) => {
    const path = parts.slice(0, i + 1).join("/");
    crumbs.push(" / ", dropTarget(el("a", { href: hashFor(path), textContent: part }), path));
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
    // The link would otherwise be dragged on its own, as a URL.
    link.draggable = false;
    const row = el("tr", { draggable: !readOnly },
      el("td", { className: e.dir ? "dir" : "" }, link),
      el("td", { className: "size", textContent: e.dir ? "" : formatSize(e.size) }),
      el("td", { className: "time", textContent: e.mtime ? new Date(e.mtime).toLocaleString() : "" }),
      ops);
    row.ondragstart = (ev) => {
      dragged = path;
      ev.dataTransfer.setData("text/plain", e.name);
      ev.dataTransfer.effectAllowed = "move";
    };
    row.ondragend = () => { dragged = null; };
    return e.dir ? dropTarget(row, path) : row;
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
  await refresh();
}

async function refresh() {
  if ($("app").hidden) return;
  await load();
  loadStorage();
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
  await refresh();
  status("已上傳 " + ok + " 個檔案" + (failed.length ? "；失敗：" + failed.join("、") : ""));
}

// --- accounts ---

const accountStatus = (text) => { $("account-status").textContent = text; };

async function loadAccounts() {
  const list = await (await api("GET", "accounts")).json();
  const items = list.map((a) => el("li", {},
    el("span", {}, a.name, el("small", {
      textContent: (a.service ? "服務帳號" : "一般帳號") + "・" + (a.readOnly ? "唯讀" : "可寫") +
        "・" + (a.home === "." ? "全部資料夾" : a.home),
    })),
    el("span", { className: "ops" },
      el("button", {
        textContent: a.readOnly ? "改為可寫" : "改為唯讀",
        onclick: () => account("PATCH", "accounts?name=" + enc(a.name), { readOnly: !a.readOnly }, "已更新 " + a.name),
      }),
      el("button", { textContent: a.service ? "重發 token" : "重設密碼", onclick: () => reset(a) }),
      el("button", {
        textContent: "刪除",
        onclick: () => {
          if (confirm("要刪除帳號 " + a.name + " 嗎？它會立即失效，檔案會保留。")) {
            account("DELETE", "accounts?name=" + enc(a.name), undefined, "已刪除 " + a.name);
          }
        },
      }))));
  $("account-list").replaceChildren(el("li", {},
    el("span", {}, "admin", el("small", { textContent: "管理員・密碼由 HAKO_PASSWORD 設定" }))), ...items);
}

// Runs one change, then shows the new list. Resolves to the response or null.
async function account(method, url, body, done) {
  $("token-box").hidden = true;
  accountStatus("");
  try {
    const res = await api(method, url, body);
    await loadAccounts();
    accountStatus(done);
    return res;
  } catch (e) {
    accountStatus(e.message);
    return null;
  }
}

function showToken(name, token) {
  $("token-name").textContent = name;
  $("token-text").value = JSON.stringify({
    mcpServers: {
      hako: { url: new URL("mcp", location.href.split("#")[0]).href, headers: { Authorization: "Bearer " + token } },
    },
  }, null, 2);
  $("token-box").hidden = false;
  $("token-text").focus();
  $("token-text").select();
}

async function reset(a) {
  let password;
  if (a.service) {
    if (!confirm("要重發 " + a.name + " 的 token 嗎？舊的會立即失效。")) return;
  } else {
    password = prompt(a.name + " 的新密碼（至少 8 個字元）");
    if (!password) return;
  }
  const res = await account("POST", "accounts/reset?name=" + enc(a.name), { password },
    a.service ? "已重發 token" : "已重設密碼，" + a.name + " 需要重新登入");
  if (res && a.service) showToken(a.name, (await res.json()).token);
}

const isService = () => $("account-form").elements.kind.value === "service";

$("account-form").onchange = (e) => {
  if (e.target.name !== "kind") return;
  $("new-password-row").hidden = isService();
  $("new-password").disabled = isService();
  $("new-readonly").checked = isService();
};

$("account-form").onsubmit = async (e) => {
  e.preventDefault();
  const name = $("new-name").value;
  const service = isService();
  const res = await account("POST", "accounts", {
    name, service, home: $("new-home").value, readOnly: $("new-readonly").checked,
    password: service ? "" : $("new-password").value,
  }, "已新增 " + name);
  if (!res) return;
  const { token } = await res.json();
  $("account-form").reset();
  $("new-password-row").hidden = $("new-password").disabled = false;
  if (token) showToken(name, token);
};

$("manage").onclick = async () => {
  $("token-box").hidden = true;
  accountStatus("");
  $("accounts").showModal();
  try {
    await loadAccounts();
  } catch (e) {
    accountStatus(e.message);
  }
};
$("accounts-close").onclick = () => $("accounts").close();
$("accounts").onclose = () => { $("token-text").value = ""; refresh(); };

// --- backup ---

const backupStatus = (text) => { $("backup-status").textContent = text; };

$("open-backup").onclick = () => { backupStatus(""); $("backup").showModal(); };
$("backup-close").onclick = () => $("backup").close();
$("backup").onclose = () => $("backup-form").reset();
$("backup-form").onsubmit = async (e) => {
  e.preventDefault();
  if ($("passphrase").value !== $("passphrase2").value) return backupStatus("兩次輸入的密語不同");
  try {
    await api("GET", "accounts"); // still signed in?
  } catch (err) {
    return backupStatus(err.message);
  }
  // A plain form post streams to disk; fetch would hold it all in memory.
  $("backup-form").submit();
  $("backup-form").reset();
  backupStatus("已開始備份，請等瀏覽器顯示下載完成。");
};

// --- events ---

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

const hasFiles = (e) => dragged === null && e.dataTransfer.types.includes("Files");
addEventListener("dragover", (e) => {
  if (!hasFiles(e)) return;
  e.preventDefault();
  if (!$("upload").hidden) $("app").classList.add("drop");
});
addEventListener("dragleave", (e) => { if (!e.relatedTarget) $("app").classList.remove("drop"); });
addEventListener("drop", (e) => {
  if (!hasFiles(e)) return;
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
  refresh();
}
start();
