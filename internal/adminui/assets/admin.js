"use strict";

const $ = (id) => document.getElementById(id);
const tokenKey = "gdstudio-embed-token:" + new URL(".", document.baseURI).pathname;
const navigationKey = "gdstudio-embed-navigation:" + new URL(".", document.baseURI).pathname;
const settingNames = ["download_provider", "gd_base_url", "navidrome_base_url", "navidrome_username", "music_dir", "max_concurrent", "poll_interval", "download_timeout"];
let token = "";
let settings = null;
let sessionId = 0;
let saving = false;
const pageSize = 20;
let jobPage = 0;
let jobPoll;
let jobFetch;
let editingQueue = false;

function remember(value) {
  try {
    if (value) sessionStorage.setItem(tokenKey, value);
    else sessionStorage.removeItem(tokenKey);
  } catch { /* The current page can still use the in-memory token. */ }
}

function restoreNavigation() {
  let saved;
  try { saved = JSON.parse(localStorage.getItem(navigationKey)); } catch { /* Use defaults. */ }
  const validFilter = saved?.status === "" || Object.hasOwn(statuses, saved?.status);
  $("job-filter").value = validFilter ? saved.status : "";
  jobPage = validFilter && Number.isSafeInteger(saved.page) && saved.page >= 0 &&
    Number.isSafeInteger(saved.page * pageSize) ? saved.page : 0;
  return saved?.view === "jobs" ? "jobs" : "settings";
}

function rememberNavigation() {
  const state = { view: $("jobs-view").hidden ? "settings" : "jobs", status: $("job-filter").value, page: jobPage };
  try { localStorage.setItem(navigationKey, JSON.stringify(state)); } catch { /* Keep browsing in memory. */ }
}

async function request(path, key, {method = "GET", body, signal} = {}) {
  const options = {
    method,
    signal,
    mode: "same-origin",
    credentials: "omit",
    redirect: "error",
    cache: "no-store",
    headers: { "Accept": "application/json", "X-API-Key": key },
  };
  if (body) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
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
  password.setCustomValidity(confirmPassword ? "服务器地址已更改，请输入新密码或清除当前凭据。" : "");
  $("password-hint").textContent = confirmPassword
    ? "服务器地址已更改，请输入新密码或清除当前凭据。"
    : clear ? "保存配置后将清除当前凭据。"
    : settings?.navidrome_password_set ? "已配置登录凭据。留空可保留，输入密码可替换。"
    : "尚未设置登录凭据。";
  const dirty = Object.keys(changes()).length > 0;
  $("save").disabled = !dirty || saving;
  return dirty;
}

function displaySettings(data) {
  settings = data;
  for (const name of settingNames) $(name).value = data[name] ?? "";
  const provider = $("download_provider");
  provider.disabled = !data.netease_enhanced_configured;
  provider.options[0].textContent = data.netease_enhanced_configured ? "GD Studio 优先，网易云增强 API 备用" : "GD Studio";
  $("download-provider-hint").textContent = data.netease_enhanced_configured
    ? "歌曲、专辑、歌单、试听、下载、封面和歌词均按此顺序获取。首选接口请求失败时自动尝试备用接口。"
    : "要启用备用接口，请在部署环境中设置 NETEASE_ENHANCED_BASE_URL。";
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
  stopJobUpdates();
  editingQueue = false;
  jobPage = 0;
  remember("");
  $("settings-form").reset();
  $("settings-form").querySelectorAll("fieldset").forEach((fieldset) => { fieldset.disabled = false; });
  $("jobs-list").replaceChildren();
  $("job-filter").value = "";
  $("new-job-form").reset();
  $("new-job-form").querySelectorAll("input, button").forEach(control => { control.disabled = false; });
  $("refresh-jobs").disabled = false;
  setNewJobOpen(false);
  $("jobs-pages").hidden = true;
  showMessage("jobs-message", "");
  showMessage("jobs-feedback", "");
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
    selectView(restoreNavigation());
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
  rememberNavigation();
  stopJobUpdates();
  if (name === "jobs") loadJobs();
}

const statuses = {
  queued: "排队中", resolving: "正在解析", downloading: "下载中", paused: "已暂停", tagging: "写入标签",
  moving: "移入音乐库", scanning: "扫描中", done: "已完成", failed: "失败", cancelled: "已取消",
};

const jobActions = { queued: "pause", resolving: "pause", downloading: "pause", paused: "resume", failed: "retry" };
const actionLabels = { pause: "暂停", resume: "恢复", retry: "重试", cancel: "取消", delete: "删除" };

function sizeLabel(bytes) {
  if (bytes < 1024) return Math.round(bytes) + " B";
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let value = bytes / 1024;
  let index = 0;
  while (value >= 1024 && index < units.length - 1) { value /= 1024; index++; }
  return Number(value.toFixed(1)) + " " + units[index];
}

function updateJobRow(row, job) {
  const field = (selector) => row.querySelector(selector);
  const title = job.title || job.track_id || job.id;
  field(".job-title").textContent = title;
  const bitrate = job.bitrate > 0 ? job.bitrate + " kbps" : "";
  const quality = job.requested_quality && (job.status === "failed" || job.requested_quality < 999)
    ? `请求档位 ${job.requested_quality}` : "";
  field(".job-detail").textContent = [job.artist, job.source, bitrate, quality].filter(Boolean).join(" · ");
  const status = field(".job-status");
  status.className = "job-status";
  if (Object.hasOwn(statuses, job.status)) status.classList.add(job.status === "downloading" ? "active" : job.status);
  status.textContent = Object.hasOwn(statuses, job.status) ? statuses[job.status] : "未知状态";

  const transferred = ["tagging", "moving", "scanning", "done"].includes(job.status);
  let total = Math.max(0, job.total_bytes || 0);
  // Older workers finished some jobs before recording their final byte counts.
  if (transferred && job.file_size > 0 && (total === 0 || job.completed_bytes !== total)) {
    total = job.file_size;
  }
  const completed = transferred && total > 0 ? total : Math.max(0, job.completed_bytes || 0);
  const percent = transferred ? 100 : total > 0 ? Math.min(100, Math.floor(completed / total * 100)) : null;
  const bar = field("progress");
  if (percent === null) bar.removeAttribute("value");
  else bar.value = percent;
  field(".job-percent").textContent = percent === null ? "—" : percent + "%";
  field(".job-completed").textContent = sizeLabel(completed);
  field(".job-total").textContent = total > 0 ? sizeLabel(total) : "未知";
  field(".job-remaining").textContent = transferred ? "0 B" : total > 0 ? sizeLabel(Math.max(0, total - completed)) : "未知";
  field(".job-speed").textContent = job.status === "downloading" ? sizeLabel(Math.max(0, job.speed_bytes_per_second || 0)) + "/s" : "—";
  const error = field(".job-error");
  error.textContent = job.status === "failed" ? job.error || "" : "";
  error.hidden = !error.textContent;
  const transition = field('[data-role="transition"]');
  transition.dataset.action = Object.hasOwn(jobActions, job.status) ? jobActions[job.status] : "";
  transition.hidden = !transition.dataset.action;
  field('[data-action="cancel"]').hidden = !Object.hasOwn(statuses, job.status) ||
    ["done", "failed", "cancelled"].includes(job.status);
  for (const button of row.querySelectorAll(".job-action:not(.job-lower-action):not([hidden])")) {
    const action = button.dataset.action;
    button.textContent = actionLabels[action];
    button.setAttribute("aria-label", actionLabels[action] + " " + title);
    button.disabled = editingQueue;
  }
  const lower = field(".job-lower-action");
  lower.hidden = transition.dataset.action !== "retry" || !job.next_lower_quality;
  if (!lower.hidden) {
    const label = `以更低的音质重试（${job.next_lower_quality}）`;
    lower.textContent = label;
    lower.setAttribute("aria-label", `${label} ${title}`);
    lower.disabled = editingQueue;
  }
  row.dataset.retryCount = job.retry_count ?? 0;
}

function renderJobs(jobs) {
  const list = $("jobs-list");
  const oldRows = new Map(Array.from(list.children, row => [row.dataset.id, row]));
  jobs.forEach((job, index) => {
    let row = oldRows.get(job.id);
    if (row) oldRows.delete(job.id);
    else {
      row = $("job-template").content.firstElementChild.cloneNode(true);
      row.dataset.id = job.id;
    }
    updateJobRow(row, job);
    if (list.children[index] !== row) list.insertBefore(row, list.children[index] || null);
  });
  for (const row of oldRows.values()) row.remove();
}

function stopJobUpdates() {
  clearTimeout(jobPoll);
  jobFetch?.abort();
  jobFetch = null;
}

function jobsVisible() {
  return token && !$("jobs-view").hidden && !document.hidden;
}

function openJobsPage(page) {
  jobPage = page;
  rememberNavigation();
  return loadJobs();
}

async function loadJobs() {
  stopJobUpdates();
  if (!jobsVisible() || editingQueue) return;
  const controller = new AbortController();
  jobFetch = controller;
  const timeout = setTimeout(() => controller.abort(), 15000);
  $("refresh-jobs").disabled = true;
  try {
    const query = new URLSearchParams({limit: pageSize, offset: pageSize * jobPage});
    if ($("job-filter").value) query.set("status", $("job-filter").value);
    const data = await request("v1/jobs?" + query, token, {signal: controller.signal});
    if (jobFetch !== controller) return;
    const jobs = data.jobs || [];
    const pageCount = Number.isSafeInteger(data.total) && data.total >= 0
      ? Math.max(1, Math.ceil(data.total / pageSize)) : null;
    if (pageCount !== null && jobPage >= pageCount) return openJobsPage(pageCount - 1);
    if (pageCount === null && !jobs.length && jobPage > 0) return openJobsPage(0);
    renderJobs(jobs);
    $("jobs-pages").hidden = !jobs.length;
    $("jobs-prev").disabled = jobPage === 0;
    $("jobs-next").disabled = !data.has_more;
    $("jobs-page").textContent = pageCount === null ? `第 ${jobPage + 1} 页` : `第 ${jobPage + 1} / ${pageCount} 页`;
    showMessage("jobs-message", jobs.length ? "" : $("job-filter").value ? "当前状态下没有任务。" : "暂无下载任务。");
  } catch (error) {
    if (jobFetch === controller) handleError("jobs-message", error);
  } finally {
    clearTimeout(timeout);
    if (jobFetch === controller) {
      jobFetch = null;
      $("refresh-jobs").disabled = false;
      if (jobsVisible()) jobPoll = setTimeout(loadJobs, 1500);
    }
  }
}

function setNewJobOpen(open) {
  $("new-job-form").hidden = !open;
  $("toggle-new-job").setAttribute("aria-expanded", String(open));
  $("toggle-new-job").textContent = open ? "收起表单" : "新建下载";
  if (open) $("job-track").focus();
}

async function changeQueue(path, options, onSuccess) {
  if (editingQueue) return;
  const current = sessionId;
  editingQueue = true;
  stopJobUpdates();
  const controls = document.querySelectorAll("#jobs-list button, #new-job-form input, #create-job, #refresh-jobs");
  controls.forEach(button => { button.disabled = true; });
  showMessage("jobs-feedback", "正在提交…");
  try {
    const result = await request(path, token, options);
    if (current === sessionId) showMessage("jobs-feedback", onSuccess(result), "success");
  } catch (error) {
    if (current === sessionId) handleError("jobs-feedback", error);
  } finally {
    if (current === sessionId) {
      editingQueue = false;
      controls.forEach(button => { button.disabled = false; });
      loadJobs();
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
$("job-filter").addEventListener("change", () => openJobsPage(0));
$("jobs-prev").addEventListener("click", () => openJobsPage(Math.max(0, jobPage - 1)));
$("jobs-next").addEventListener("click", () => openJobsPage(jobPage + 1));
document.addEventListener("visibilitychange", () => document.hidden ? stopJobUpdates() : loadJobs());
$("toggle-new-job").addEventListener("click", () => setNewJobOpen($("new-job-form").hidden));
$("new-job-form").addEventListener("submit", event => {
  event.preventDefault();
  for (const id of ["job-source", "job-track", "job-library"]) $(id).value = $(id).value.trim();
  if (!$("new-job-form").reportValidity()) return;
  const body = {source: $("job-source").value, track_id: $("job-track").value, library_id: $("job-library").value, title: $("job-title").value.trim()};
  changeQueue("v1/jobs", {method: "POST", body}, result => {
    $("job-track").value = "";
    $("job-title").value = "";
    $("job-filter").value = "";
    jobPage = 0;
    rememberNavigation();
    setNewJobOpen(false);
    $("toggle-new-job").focus();
    return result.existing || result.message === "job already exists" ? "该曲目已在任务列表中。" : "已加入下载队列。";
  });
});
$("jobs-list").addEventListener("click", event => {
  const button = event.target.closest(".job-action");
  if (!button || button.hidden) return;
  const row = button.closest(".job");
  const action = button.dataset.action;
  const path = "v1/jobs/" + encodeURIComponent(row.dataset.id);
  if (action === "delete") {
    if (window.confirm("确定删除「" + row.querySelector(".job-title").textContent + "」的下载任务吗？")) {
      changeQueue(path, {method: "DELETE"}, () => "任务已删除。");
    }
    return;
  }
  if (action === "retry" || action === "retry-lower") {
    const body = {lower_quality: action === "retry-lower", retry_count: Number(row.dataset.retryCount)};
    changeQueue(path + "/retry", {method: "POST", body}, result => `已按 ${result.requested_quality} 档重新排队。`);
    return;
  }
  const confirmation = {pause: "任务已暂停。", resume: "任务已恢复排队。", cancel: "任务已取消。"};
  changeQueue(path + "/" + action, {method: "POST"}, () => confirmation[action]);
});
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
    const saved = await request("v1/settings", token, {method: "PATCH", body: patch});
    if (current !== sessionId) return;
    displaySettings(saved);
    const message = Object.hasOwn(patch, "download_provider")
      ? "网易云接口顺序已生效。" + (saved.restart_required ? "其他已更改的配置将在重启后生效。" : "")
      : saved.restart_required ? "配置已保存，重启后生效。" : "配置已保存。";
    showMessage("save-message", message, "success");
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
