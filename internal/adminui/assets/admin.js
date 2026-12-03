"use strict";

const $ = (id) => document.getElementById(id);
const tokenKey = "gdstudio-embed-token:" + new URL(".", document.baseURI).pathname;
const settingNames = ["gd_base_url", "navidrome_base_url", "navidrome_username", "music_dir", "max_concurrent", "poll_interval", "download_timeout"];
let token = "";
let settings = null;
let sessionId = 0;
let saving = false;
let loadingJobs = false;

function remember(value) {
  try {
    if (value) sessionStorage.setItem(tokenKey, value);
    else sessionStorage.removeItem(tokenKey);
  } catch { /* The current page can still use the in-memory token. */ }
}

async function request(path, key, patch) {
  const options = {
    method: patch ? "PATCH" : "GET",
    mode: "same-origin",
    credentials: "omit",
    redirect: "error",
    cache: "no-store",
    headers: { "Accept": "application/json", "X-API-Key": key },
  };
  if (patch) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(patch);
  }
  let response;
  try {
    response = await fetch(path, options);
  } catch {
    throw new Error("无法连接 Embed 服务，请检查网络后重试。");
  }
  const data = await response.json().catch(() => null);
  if (!response.ok) {
    let message = typeof data?.error === "string" ? data.error : "服务返回 HTTP " + response.status;
    if (response.status === 401) message = "Token 无效或已过期，请重新登录。";
    const error = new Error(message);
    error.status = response.status;
    throw error;
  }
  if (!data || typeof data !== "object") throw new Error("服务返回了无法识别的数据。");
  return data;
}

function showMessage(id, message, kind = "") {
  const element = $(id);
  element.textContent = message;
  element.classList.toggle("error", kind === "error");
  element.classList.toggle("success", kind === "success");
}

function passwordOriginChanged() {
  if (!settings?.navidrome_password_set) return false;
  try {
    return new URL(settings.navidrome_base_url).origin !== new URL($("navidrome_base_url").value).origin;
  } catch { return false; }
}

function changes() {
  const patch = {};
  if (!settings) return patch;
  for (const name of settingNames) {
    const element = $(name);
    const value = name === "max_concurrent" ? element.valueAsNumber : element.value.trim();
    if (value !== settings[name]) patch[name] = value;
  }
  if ($("clear-password").checked) patch.navidrome_password = "";
  else if ($("navidrome_password").value !== "") patch.navidrome_password = $("navidrome_password").value;
  return patch;
}

function updateEditor() {
  const concurrency = $("max_concurrent");
  // An existing deployment may keep a larger value until this setting is edited.
  concurrency.setCustomValidity(settings && concurrency.valueAsNumber !== settings.max_concurrent && concurrency.valueAsNumber > 256
    ? "并发任务数最多为 256。" : "");
  const clear = $("clear-password").checked;
  const password = $("navidrome_password");
  password.disabled = clear;
  const confirmPassword = passwordOriginChanged() && !clear && !password.value;
  password.setCustomValidity(confirmPassword ? "服务器地址已更改，请重新输入密码或选择清除已保存的密码。" : "");
  $("password-hint").textContent = confirmPassword
    ? "服务器地址已更改，请重新输入密码或选择清除已保存的密码。"
    : clear ? "保存配置后将清除当前密码。"
    : settings?.navidrome_password_set ? "已有密码。留空可保留，输入新密码可替换。"
    : "尚未设置密码。";
  const dirty = Object.keys(changes()).length > 0;
  $("save").disabled = !dirty || saving;
  return dirty;
}

function displaySettings(data) {
  settings = data;
  for (const name of settingNames) $(name).value = data[name] ?? "";
  $("navidrome_password").value = "";
  $("clear-password").checked = false;
  $("clear-password-row").hidden = !data.navidrome_password_set;
  $("restart-note").hidden = !data.restart_required;
  updateEditor();
}

function logout(message = "") {
  sessionId++;
  token = "";
  settings = null;
  saving = false;
  loadingJobs = false;
  remember("");
  $("settings-form").reset();
  $("settings-form").querySelectorAll("fieldset").forEach((fieldset) => { fieldset.disabled = false; });
  $("jobs-list").replaceChildren();
  $("console").hidden = true;
  $("logout").hidden = true;
  $("login-view").hidden = false;
  $("token").value = "";
  $("save").textContent = "保存配置";
  showMessage("login-error", message, "error");
  $("token").focus();
}

function handleError(id, error) {
  if (error.status === 401) logout(error.message);
  else showMessage(id, error.message, "error");
}

async function login(key) {
  const current = ++sessionId;
  $("login-button").disabled = true;
  $("login-button").textContent = "正在登录…";
  showMessage("login-error", "");
  try {
    const data = await request("v1/settings", key);
    if (current !== sessionId) return;
    token = key;
    remember(key);
    displaySettings(data);
    showMessage("save-message", "");
    $("token").value = "";
    $("login-view").hidden = true;
    $("logout").hidden = false;
    $("console").hidden = false;
    selectView("settings");
  } catch (error) {
    if (current !== sessionId) return;
    if (error.status === 401 || error.status === 403) remember("");
    showMessage("login-error", error.message, "error");
    $("token").focus();
  } finally {
    $("login-button").disabled = false;
    $("login-button").textContent = "登录";
  }
}

function selectView(name) {
  for (const view of ["settings", "jobs"]) {
    const selected = view === name;
    $(view + "-view").hidden = !selected;
    if (selected) $(view + "-tab").setAttribute("aria-current", "page");
    else $(view + "-tab").removeAttribute("aria-current");
  }
  $(name + "-title").focus({preventScroll: true});
  window.scrollTo(0, 0);
  if (name === "jobs") loadJobs();
}

const statuses = {
  queued: "排队中", resolving: "正在解析", downloading: "下载中", tagging: "写入标签",
  moving: "移入音乐库", scanning: "扫描中", done: "已完成", failed: "失败", cancelled: "已取消",
};

function jobRow(job) {
  const row = document.createElement("li");
  const info = document.createElement("div");
  const title = document.createElement("strong");
  const detail = document.createElement("small");
  const state = document.createElement("span");
  row.className = "job";
  title.textContent = job.title || job.track_id || job.id;
  const bitrate = job.bitrate > 0 ? job.bitrate + " kbps" : "";
  detail.textContent = [job.artist, job.source, bitrate].filter(Boolean).join(" · ");
  state.className = job.status === "failed" ? "job-status failed" : "job-status";
  const progress = job.status === "downloading" && Number.isFinite(job.progress) ? " " + job.progress + "%" : "";
  state.textContent = (Object.hasOwn(statuses, job.status) ? statuses[job.status] : job.status || "未知") + progress;
  info.append(title, detail);
  row.append(info, state);
  return row;
}

async function loadJobs() {
  if (loadingJobs) return;
  const current = sessionId;
  loadingJobs = true;
  $("refresh-jobs").disabled = true;
  showMessage("jobs-message", "正在读取任务…");
  try {
    const data = await request("v1/jobs", token);
    if (current !== sessionId) return;
    const jobs = data.jobs || [];
    $("jobs-list").replaceChildren(...jobs.map(jobRow));
    showMessage("jobs-message", jobs.length ? "" : "暂无下载任务。在客户端添加歌曲后，可在这里查看进度。");
  } catch (error) {
    if (current === sessionId) handleError("jobs-message", error);
  } finally {
    if (current === sessionId) {
      loadingJobs = false;
      $("refresh-jobs").disabled = false;
    }
  }
}

$("host").textContent = location.host;
$("login-form").addEventListener("submit", (event) => {
  event.preventDefault();
  login($("token").value.trim());
});
$("logout").addEventListener("click", () => logout());
$("settings-tab").addEventListener("click", () => selectView("settings"));
$("jobs-tab").addEventListener("click", () => selectView("jobs"));
$("refresh-jobs").addEventListener("click", loadJobs);
$("settings-form").addEventListener("input", () => {
  showMessage("save-message", updateEditor() ? "有未保存的更改" : "");
});
$("settings-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (saving || !updateEditor() || !$("settings-form").reportValidity()) return;
  const patch = changes();
  const current = sessionId;
  saving = true;
  $("settings-form").querySelectorAll("fieldset").forEach((fieldset) => { fieldset.disabled = true; });
  $("save").disabled = true;
  $("save").textContent = "正在保存…";
  showMessage("save-message", "");
  try {
    const saved = await request("v1/settings", token, patch);
    if (current !== sessionId) return;
    displaySettings(saved);
    showMessage("save-message", saved.restart_required ? "配置已保存，重启后生效。" : "配置已保存。", "success");
  } catch (error) {
    if (current === sessionId) handleError("save-message", error);
  } finally {
    if (current === sessionId) {
      saving = false;
      $("settings-form").querySelectorAll("fieldset").forEach((fieldset) => { fieldset.disabled = false; });
      $("save").textContent = "保存配置";
      updateEditor();
    }
  }
});
try {
  const savedToken = sessionStorage.getItem(tokenKey);
  if (savedToken) login(savedToken);
} catch { /* Optional browser storage. */ }
