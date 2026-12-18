"use strict";

function esc(s) {
  return String(s ?? "").replace(
    /[&<>"]/g,
    (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" })[c],
  );
}

const usagePercent = new Intl.NumberFormat("zh-CN", {
  style: "percent", maximumFractionDigits: 1,
});

function usageWindowView(account, key) {
  const window = account.usage?.windows?.[key];
  if (!window) return null;
  const ratio = window.utilization;
  const legacyMissing = !window.observed_at && window.status === "exceeded_limit" && ratio === 0;
  const hasRatio = Number.isFinite(ratio) && ratio >= 0 && !legacyMissing;
  const reset = window.resets_at > 0 ? new Date(window.resets_at * 1000) : null;
  const pending = reset && Date.now() >= reset.getTime();
  return {
    ratio: hasRatio ? ratio : null,
    percent: hasRatio ? usagePercent.format(ratio) : "未返回比例",
    reset: reset ? `${fmtTime(reset).slice(5, 16)} 重置` : "重置时间未提供",
    recorded: fmtTime(window.utilization_at || window.observed_at || account.usage_updated_at),
    pending,
  };
}

function usageWindowText(account, key) {
  const view = usageWindowView(account, key);
  if (!view) return "暂无记录";
  return [
    view.ratio === null ? view.percent : `已用 ${view.percent}`,
    view.pending ? `${view.reset}，已到期，待更新` : view.reset,
    view.recorded ? `记录于 ${view.recorded}` : "",
  ].filter(Boolean).join("\n");
}

function accountPlanText(plan) {
  if (!plan) return "—";
  return plan === "claude_free" ? "Free" : plan;
}

function renderAccountUsage(account, key) {
  const view = usageWindowView(account, key);
  if (!view) return '<span class="account-usage-empty">暂无记录</span>';
  const { ratio, percent, reset, recorded, pending } = view;
  const tone = pending || ratio === null ? "pending" : ratio >= 1 ? "full" : ratio >= 0.8 ? "high" : "normal";
  return `<div class="account-usage ${tone}"${recorded ? ` title="记录于 ${esc(recorded)}"` : ""}>
    <div class="account-usage-head"><strong>${esc(percent)}</strong><span title="${esc(reset)}">${pending ? "已到期，待更新" : esc(reset)}</span></div>
    ${ratio === null ? "" : `<progress max="1" value="${ratio}" aria-label="${key === "5h" ? "5 小时" : "7 天"}已用 ${esc(percent)}"></progress>`}
    ${recorded ? `<div class="account-usage-recorded" title="${esc(recorded)}">记录于 ${esc(recorded.slice(5))}</div>` : ""}
  </div>`;
}

const AUTH_TOKEN_KEY = "claude2api_credential";
const AUTH_ROLE_KEY = "claude2api_role";
let authToken = localStorage.getItem(AUTH_TOKEN_KEY) || "";
let authRole = localStorage.getItem(AUTH_ROLE_KEY) || "";

function saveAuth(token, role) {
  authToken = token;
  authRole = role;
  localStorage.setItem(AUTH_TOKEN_KEY, token);
  localStorage.setItem(AUTH_ROLE_KEY, role);
}

function clearAuth() {
  authToken = authRole = "";
  localStorage.removeItem(AUTH_TOKEN_KEY);
  localStorage.removeItem(AUTH_ROLE_KEY);
}

// Include response-body reads in the deadline; a stalled JSON body must not
// leave a page permanently loading. Streaming completions use their own lifetime.
async function requestJSON(path, options = {}, timeout = 30000) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeout);
  try {
    const response = await fetch(path, { cache: "no-store", ...options, signal: controller.signal });
    const body = await response.text();
    if (response.status === 204 || response.status === 205) return { response, data: {} };
    let data;
    try { data = JSON.parse(body); }
    catch {
      const requestID = response.headers.get("X-Request-ID") || response.headers.get("request-id");
      const isHTML = /text\/html/i.test(response.headers.get("Content-Type") || "") || /^\s*<!doctype html|^\s*<html/i.test(body);
      if (!requestID && (response.headers.get("cf-mitigated") === "challenge" || ([403, 503].includes(response.status) && isHTML))) {
        throw new Error(`入口返回了拦截或验证页面（HTTP ${response.status}），请检查当前域名的 WAF / Access 配置；此响应未携带应用请求 ID`);
      }
      throw new Error(`服务返回了无效响应（HTTP ${response.status}），请稍后重试`);
    }
    return { response, data };
  } catch (error) {
    if (controller.signal.aborted) throw new Error("请求超时，请检查服务或数据库连接后重试");
    throw error;
  } finally {
    clearTimeout(timer);
  }
}

function errorMessage(data, status) {
  return (typeof data.error === "string" ? data.error : data.error?.message) || `HTTP ${status}`;
}

function fmtTime(t) {
  if (!t) return "";
  const d = new Date(t),
    pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function activeRateLimits(account) {
  return (account.rate_limits || []).filter((limit) => Date.parse(limit.until) > Date.now());
}

const setupStages = { thinking_settings: "思考设置", conversation_creation: "创建会话" };

function activeSetupDenials(a) {
  const now = Date.now();
  return Object.entries(a.native_setup_denials || {}).filter(([stage, until]) =>
    Object.hasOwn(setupStages, stage) && Date.parse(until) > now);
}

const accountLabels = {
  active: "正常", limited: "限额", expired: "失效", disabled: "禁用",
};

function credentialOf(a) {
  return a.credential_status || (a.status === "limited" ? "active" : a.status);
}

const lookupReasons = {
  timeout: "查询超时",
  connection_failed: "连接失败",
  invalid_response: "响应格式异常",
  redirect: "查询被重定向",
  missing_identity: "缺少账号信息",
  missing_organization: "组织信息不全",
  lookup_failed: "查询未完成",
  http_403: "查询被拒（403）",
  http_429: "查询受限（429）",
};

function credentialLabel(a) {
  const status = credentialOf(a);
  if (status === "expired") {
    if (a.status_reason === "login_redirect_confirmed") return "两次跳转至登录页";
    if (a.status_reason === "account_check_session_rejected") return "会话被拒（401）";
    return "旧记录，原因未记录";
  }
  if (status === "identity_mismatch") return "账号身份不匹配";
  if (status === "organization_unavailable") return "组织不可用";
  if (a.has_session === false) return "缺少会话凭据";
  if (status === "error") {
    if (Object.hasOwn(lookupReasons, a.status_reason)) return lookupReasons[a.status_reason];
    const match = /^http_([45]\d\d)$/.exec(a.status_reason);
    return match ? `查询失败（${match[1]}）` : "查询失败，原因未记录";
  }
  return status === "active" ? "正常" : "状态待核实";
}

function statusOf(a) {
  if (a.disabled || a.status === "disabled") return "disabled";
  if (credentialOf(a) !== "active" || a.has_session === false) return "expired";
  if (activeRateLimits(a).length) return "limited";
  return "active";
}

function confirmedExpired(a) {
  return statusOf(a) === "expired" && a.credential_status === "expired";
}

function readPreference(key) {
  try { return localStorage.getItem("claude2api." + key); }
  catch { return null; }
}

function savePreference(key, value) {
  try { localStorage.setItem("claude2api." + key, value); }
  catch { /* A restricted browser can still use the in-page selection. */ }
}

// Capture the original option values before Tom Select rewrites the element.
function rememberSelection(select, key) {
  const saved = readPreference(key);
  if ([...select.options].some(o => o.value === saved)) select.value = saved;
  select.addEventListener("change", () => savePreference(key, select.value));
}

const effortLevels = ["low", "medium", "high", "xhigh", "max"];
const effortNames = ["低", "中", "高", "极高", "最高"];

function rateLimitText(account) {
  return activeRateLimits(account).map((limit) => {
    const scope = limit.scope === "all" ? "全部模型" : limit.scope;
    const source = { usage_window: "官方额度窗口", official_reset: "官方恢复时间", retry_after: "上游 Retry-After", fallback: "未提供官方时间，退避重试" }[limit.source] || "上游限额";
    const seconds = Math.max(1, Math.ceil((Date.parse(limit.until) - Date.now()) / 1000));
    const remaining = seconds < 60 ? `${seconds} 秒` : `${Math.ceil(seconds / 60)} 分钟`;
    return `${scope} · ${limit.temporary ? "临时限流 · " : ""}${source}\n${fmtTime(limit.until)} 恢复调度（约 ${remaining}）`;
  }).join("\n");
}

function initAdmin(initialPage = "overview", currentRole = "admin") {
  const adminRoot = document.querySelector(".view-admin");
  const $ = (sel) => adminRoot.querySelector(sel);

  for (const select of adminRoot.querySelectorAll("select.effort-picker")) {
    const chat = select.id === "test-effort";
    if (!chat) select.add(new Option("跟随客户端", ""));
    const prefix = chat ? "思考 · " : "";
    select.add(new Option(prefix + "自动 (auto)", "auto"));
    effortLevels.forEach((level, i) => select.add(new Option(`${prefix}${effortNames[i]} (${level})`, level)));
  }
  rememberSelection($("#test-effort"), "chat.effort");
  rememberSelection($("#page-size"), "pageSize.accounts");
  rememberSelection($("#logs-page-size"), "pageSize.logs");
  for (const select of adminRoot.querySelectorAll("select")) {
    if (typeof TomSelect === "function" && !select.tomselect) new TomSelect(select, {
      controlInput: null,
      allowEmptyOption: select.classList.contains("effort-picker"),
      copyClassesToDropdown: false,
      onDelete: () => false,
      onInitialize() { this.control.setAttribute("aria-label", select.getAttribute("aria-label")); },
    });
  }

const selectedAccounts = new Set();
let ACCOUNTS = [];
let changingAccounts = false;
let exportingAccounts = false;
let detailAccount = "";
let detailRequest = 0;

let filterStatus = "all";
let searchKw = "";
let curPage = 1;
let pageSize = Number($("#page-size").value);

const CONFIG_FIELDS = [
  "proxy",
  "retry_count",
  "chat_delete",
  "detailed_api_log",
  "status_check_interval_seconds",
  "remove_invalid_account",
  "auto_mode_model", "auto_mode_effort",
  "session_title_model", "session_title_effort",
];

const CONFIG_DEFAULTS = {
  retry_count: 0,
  chat_delete: true,
  detailed_api_log: false,
  status_check_interval_seconds: 21600,
  remove_invalid_account: false,
};

async function api(path, method = "GET", body = null, stream = false, signal) {
  const opt = { method, headers: {} };
  if (authToken) opt.headers.Authorization = "Bearer " + authToken;
  if (body) {
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  const result = stream
    ? { response: await fetch(path, { ...opt, cache: "no-store", signal }) }
    : await requestJSON(path, opt, method === "POST" ? 60000 : 30000);
  const res = result.response;
  if (res.status === 401) {
    clearAuth();
    window.location.href = "/";
    throw new Error("未登录");
  }
  if (stream && res.ok) return res;
  const data = result.data ?? await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(errorMessage(data, res.status));
  return data;
}

let msgTimer = null;

function showMsg(text, kind = "") {
  const el = $("#msg");
  if (msgTimer) {
    clearTimeout(msgTimer);
    msgTimer = null;
  }
  el.textContent = text;
  el.className = "msg" + (kind ? " " + kind : "");
  if (!text) {
    el.classList.add("hidden");
    return;
  }

  msgTimer = setTimeout(
    () => {
      el.classList.add("hidden");
      msgTimer = null;
    },
    kind === "err" ? 4500 : 3000,
  );
}

function confirmDialog(body, { title = "确认操作", okText = "确认删除", danger = true } = {}) {
  const dialog = $("#confirm-mask");
  if (dialog.open) return Promise.resolve(false);
  $("#confirm-title").textContent = title;
  $("#confirm-body").textContent = body;
  const accept = $("#confirm-ok");
  accept.textContent = okText;
  accept.className = danger ? "btn btn-danger-solid" : "btn btn-primary";
  dialog.returnValue = "";
  return new Promise(resolve => {
    accept.onclick = () => dialog.close("confirm");
    $("#confirm-cancel").onclick = () => dialog.close();
    dialog.addEventListener("close", () => resolve(dialog.returnValue === "confirm"), { once: true });
    dialog.showModal();
  });
}

function accountStatusBadge(account) {
  const limits = activeRateLimits(account);
  const status = statusOf(account);
  let badge = statusBadge(status);
  if (status === "disabled" || status === "expired") {
    const reason = credentialLabel(account);
    if (status === "disabled" && reason === "正常") return badge;
    const prior = status === "disabled" ? "失效 · " : "";
    return `<span class="account-limit">${badge}<small>${prior}${esc(reason)}</small></span>`;
  }
  if (limits.length && status === "limited") {
    if (limits.every(limit => limit.temporary)) badge = '<span class="badge limited">临时限流</span>';
    const until = Math.max(...limits.map((limit) => Date.parse(limit.until)));
    badge = `<span class="account-limit" title="${esc(rateLimitText(account))}">${badge}<small>${esc(fmtTime(until).slice(5, 16))} 到期</small></span>`;
  }
  return badge;
}

function renderStats() {
  const counts = Object.fromEntries(Object.keys(accountLabels).map(key => [key, 0]));
  for (const account of ACCOUNTS) counts[statusOf(account)]++;
  counts.all = ACCOUNTS.length;
  for (const [key, count] of Object.entries(counts)) $("#cnt-" + key).textContent = count;
  const confirmed = ACCOUNTS.filter(confirmedExpired).length;
  const cleanup = $("#btn-del-expired");
  cleanup.disabled = changingAccounts || !confirmed;
  cleanup.title = `仅移除已确认会话失效的 ${confirmed} 个账号，保留查询失败和禁用账号`;
  const note = $("#account-status-note");
  note.textContent = {
    expired: `已暂停调用。其中 ${confirmed} 个已确认会话失效，${counts.expired - confirmed} 个未通过校验。查询超时或受限时可稍后刷新。`,
    disabled: "手动禁用的账号不参与调用或定时检查。恢复只解除禁用，原校验结果仍然有效。",
  }[filterStatus] || "";
  note.classList.toggle("hidden", !note.textContent);
  for (const button of $("#status-tabs").querySelectorAll(".tab")) {
    const active = button.dataset.status === filterStatus;
    button.classList.toggle("active", active);
    button.setAttribute("aria-pressed", String(active));
  }
}

function statusBadge(status) {
  return `<span class="badge ${esc(status)}">${esc(accountLabels[status])}</span>`;
}

function renderCapacity(capacity) {
  const panel = $("#account-capacity");
  const help = $("#capacity-help-text");
  help.parentElement.hidden = !capacity;
  panel.replaceChildren();
  if (!capacity) {
    panel.textContent = "暂无运行数据";
    return;
  }
  const values = [
    ["占用并发", capacity.active_completions, "包括正在生成、等待工具回执和正在停止的生成"],
    ["等待工具", capacity.waiting_tools, "等待工具返回结果的会话"],
    ["待补回执", capacity.waiting_receipts, "连接已结束，仍在等待回执的会话"],
    ["本地会话", `${capacity.sessions ?? 0} / ${capacity.max_sessions ?? "—"}`, "此服务进程保留的会话总数，包含可回收的空闲会话"],
    ["空闲可回收", capacity.reclaimable ?? "—", "已完成并可在容量满时释放的会话"],
  ];
  help.textContent = `上限由本项目按服务进程设置，和上游额度、账号总数无关。每个账号最多同时占用 ${capacity.max_per_account} 个并发位。` +
    `已完成的对话最多空闲保留 ${(capacity.idle_seconds ?? 300) / 60} 分钟。满时优先回收最早空闲的对话，正在生成或等待工具的会话会保留。` +
    `新请求等待约 ${capacity.wait_seconds ?? 3} 秒仍无空位时返回 429。各项可能重叠，请勿相加。`;
  panel.innerHTML = values.map(([label, value, hint]) =>
    `<span title="${hint}">${label}<b>${esc(value ?? 0)}</b></span>`).join("");
  if (capacity.stale_tool_waits > 0) {
    panel.innerHTML += `<small>${Number(capacity.stale_tool_waits)} 个工具等待超过 5 分钟</small>`;
  }
  if (capacity.stopping_completions > 0) {
    panel.innerHTML += `<small>${Number(capacity.stopping_completions)} 个生成正在停止</small>`;
  }
  if (capacity.sessions >= capacity.max_sessions && capacity.reclaimable === 0) {
    panel.innerHTML += "<small>本地会话已满，暂无可回收会话</small>";
  }
}

function fmtSurvived(t) {
  if (!t) return "—";
  const ms = Date.parse(t);
  if (isNaN(ms)) return "—";
  let sec = Math.floor((Date.now() - ms) / 1000);
  if (sec < 0) sec = 0;
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d} 天 ${h} 小时`;
  if (h > 0) return `${h} 小时 ${m} 分钟`;
  if (m > 0) return `${m} 分钟`;
  return `${sec} 秒`;
}

function filteredAccounts() {
  const kw = searchKw.trim().toLowerCase();
  return ACCOUNTS.filter((a) => {
    if (filterStatus !== "all" && statusOf(a) !== filterStatus) return false;
    if (kw) {
      const hay = `${a.email || ""} ${a.org_uuid || ""}`.toLowerCase();
      if (!hay.includes(kw)) return false;
    }
    return true;
  });
}

function selectedRows() {
  return ACCOUNTS.filter(a => selectedAccounts.has(a.id));
}

function updateAccountSelection(rows = filteredAccounts()) {
  const selected = selectedRows();
  const disabled = selected.filter(a => a.disabled).length;
  const checks = [...$("#acc-body").querySelectorAll(".account-check")];
  for (const check of checks) {
    check.checked = selectedAccounts.has(Number(check.value));
    check.disabled = changingAccounts;
    check.closest("tr").classList.toggle("selected", check.checked);
  }
  const checked = checks.filter(c => c.checked).length;
  const all = $("#account-check-all");
  all.disabled = changingAccounts || !checks.length;
  all.checked = checked > 0 && checked === checks.length;
  all.indeterminate = checked > 0 && checked < checks.length;
  $("#account-batch").classList.toggle("hidden", !selected.length);
  $("#account-selected").textContent = `已选 ${selected.length} 个账号`;
  const selectAll = $("#account-select-filtered");
  selectAll.classList.toggle("hidden", rows.length <= selected.length);
  selectAll.textContent = `选择全部 ${rows.length} 个匹配账号`;
  $("#account-export").disabled = changingAccounts || exportingAccounts || !selected.length;
  $("#account-disable").disabled = changingAccounts || selected.length === disabled;
  $("#account-restore").disabled = changingAccounts || !disabled;
  $("#account-delete").disabled = changingAccounts || !selected.length;
  $("#account-clear").disabled = selectAll.disabled = changingAccounts;
  for (const button of $("#acc-body").querySelectorAll(".act-del")) button.disabled = changingAccounts;
}

function renderTable() {
  const body = $("#acc-body");
  const rows = filteredAccounts();
  // Keep selections across pages, never across changes to the result set.
  const matching = new Set(rows.map(a => a.id));
  for (const id of selectedAccounts) if (!matching.has(id)) selectedAccounts.delete(id);
  const totalPages = Math.max(1, Math.ceil(rows.length / pageSize));
  curPage = Math.min(curPage, totalPages);
  const start = (curPage - 1) * pageSize;
  const pageRows = rows.slice(start, start + pageSize);

  body.innerHTML = pageRows.map(a => {
    const updated = fmtTime(a.updated_at);
    return `<tr data-email="${esc(a.email)}" data-id="${a.id}">
      <td><input class="account-check" type="checkbox" value="${a.id}" aria-label="选择 ${esc(a.email)}"></td>
      <td><span class="account-email mono" title="${esc(a.email)}">${esc(a.email)}</span>
        <small class="account-meta">${esc(accountPlanText(a.subscription_plan))} · 已添加 ${esc(fmtSurvived(a.created_at))}</small></td>
      <td>${accountStatusBadge(a)}</td>
      <td class="account-usage-cell">${renderAccountUsage(a, "5h")}</td>
      <td class="account-usage-cell">${renderAccountUsage(a, "7d")}</td>
      <td class="mono" title="${esc(updated)}">${esc(updated.slice(5, 16) || "—")}</td>
      <td>
        <button class="btn-sm act-detail">详情</button>
        <button class="btn-sm act-refresh"${a.disabled ? ' disabled title="禁用期间不检查账号"' : ""}>刷新</button>
        <button class="btn-sm btn-danger act-del">删除</button>
      </td>
    </tr>`;
  }).join("") || `<tr><td colspan="7" class="empty">${ACCOUNTS.length ? "没有符合条件的账号" : "暂无账号"}</td></tr>`;
  updateAccountSelection(rows);
  renderPager($("#pager"), rows.length, curPage, pageSize);
}

function renderPager(pager, total, page, size) {
  const last = Math.max(1, Math.ceil(total / size));
  const button = (label, target, disabled = false) => {
    const current = target === page;
    return `<button class="page-btn${current ? " active" : ""}" data-page="${target}"${current ? ' aria-current="page"' : ""}${disabled ? " disabled" : ""}>${label}</button>`;
  };
  let html = "";
  if (last > 1) {
    const pages = new Set([1, 2, page - 1, page, page + 1, last - 1, last]);
    html = button("上一页", page - 1, page === 1);
    let prev = 0;
    for (const p of [...pages].sort((a, b) => a - b)) {
      if (p < 1 || p > last) continue;
      if (p - prev > 1) html += '<span class="page-gap">…</span>';
      html += button(p, p);
      prev = p;
    }
    html += button("下一页", page + 1, page === last);
  }
  pager.innerHTML = html + `<span class="pager-info">共 ${total} 条${last > 1 ? ` · ${page}/${last} 页` : ""}</span>`;
}

function rerender() {
  nextStatusExpiry = Infinity;
  for (const account of ACCOUNTS) {
    for (const limit of activeRateLimits(account)) nextStatusExpiry = Math.min(nextStatusExpiry, Date.parse(limit.until));
  }
  renderStats();
  renderTable();
  updateDetailUsage();
}

let accountsRequest = 0;
let nextStatusExpiry = Infinity;
async function loadAccounts() {
  const request = ++accountsRequest;
  $("#btn-refresh").disabled = true;
  try {
    const data = await api("/api/accounts");
    if (request !== accountsRequest) return;
    checkDashboardRevision(data.web_revision);
    ACCOUNTS = data.accounts || [];
    rerender();
    renderCapacity(data.native);
    $("#stats").textContent = `更新于 ${fmtTime(new Date()).slice(11)}`;
  } catch (e) {
    if (request !== accountsRequest) return;
    $("#stats").textContent = ACCOUNTS.length ? "刷新失败，显示上次结果" : "读取失败";
    if (!ACCOUNTS.length) {
      $("#acc-body").innerHTML = `<tr><td colspan="7" class="empty">${esc(e.message)}。请刷新列表重试。</td></tr>`;
    }
    showMsg("加载账号失败：" + e.message, "err");
  } finally {
    if (request === accountsRequest) $("#btn-refresh").disabled = false;
  }
}

// Only reload the visible list. A later explicit refresh supersedes an older read.
setInterval(() => {
  if (document.hidden || currentRole !== "admin" || $("#page-accounts").classList.contains("hidden") ||
      changingAccounts || $("#btn-refresh").disabled || $("#confirm-mask").open) return;
  loadAccounts();
}, 30000);
setInterval(() => {
  if (document.hidden || currentRole !== "admin" || $("#page-accounts").classList.contains("hidden") || Date.now() < nextStatusExpiry) return;
  rerender();
}, 1000);

async function fetchModels() {
  const data = await api("/v1/models");
  return data.data || [];
}

function modelNames(models) {
  return [...new Set(models.map((m) => m.id).filter(Boolean))];
}

function renderAPIExamples(model) {
  const text = "请用一句话介绍你自己。";
  const messages = [{ role: "user", content: text }];
  const examples = {
    chat: { model, messages, reasoning_effort: "auto", stream: false },
    responses: { model, input: text, reasoning: { effort: "medium" } },
    messages: { model, max_tokens: 1024, messages, output_config: { effort: "high" } },
    models: { object: "list", data: [{ id: model, object: "model" }] },
  };
  for (const [id, example] of Object.entries(examples)) {
    $("#api-" + id + "-example").textContent = JSON.stringify(example, null, 2);
  }
}

async function loadAPIDocs() {
  $("#api-base").textContent = window.location.origin;
  renderAPIExamples("<请填入可用模型 ID>");
  try {
    const [id] = modelNames(await fetchModels());
    if (id) renderAPIExamples(id);
  } catch {
    // Examples remain readable even while the model catalog is unavailable.
  }
}

async function loadAccountModels() {
  const box = $("#account-models");
  box.textContent = "加载中…";
  try {
    const names = modelNames(await fetchModels());
    box.innerHTML = names.length
      ? names
          .map(
            (name) =>
              `<button type="button" class="model-pill model-icon-label" data-model="${esc(name)}">${esc(name)}</button>`,
          )
          .join("")
      : '<span class="model-empty">暂无套餐可用模型，请先刷新账号</span>';
  } catch (e) {
    box.innerHTML = `<span class="model-error">加载失败：${esc(e.message)}</span>`;
  }
}

function refreshAccountsPage() {
  loadAccounts();
  if ($("#model-list-panel").open) loadAccountModels();
}

function setProgress(id, completed, total, text = `${completed}/${total}`) {
  const box = $(id);
  box.classList.remove("hidden");
  box.querySelector("progress").max = total;
  box.querySelector("progress").value = completed;
  box.querySelector(".task-progress-text").textContent = text;
}

async function importAccounts() {
  const text = $("#import-keys").value;
  if (!text.trim()) return showMsg("请输入 sessionKey", "err");
  const btn = $("#btn-import-submit");
  btn.disabled = true;
  try {
    const r = await api("/api/accounts/import", "POST", { session_keys: text }, true);
    const reader = r.body.getReader(), decoder = new TextDecoder();
    let buffer = "", result;
    while (true) {
      const { value, done } = await reader.read();
      buffer += decoder.decode(value, { stream: !done });
      const events = buffer.split("\n\n");
      buffer = events.pop();
      for (const event of events) {
        const line = event.split("\n").find((line) => line.startsWith("data:"));
        if (!line) continue;
        result = JSON.parse(line.slice(5));
        btn.textContent = result.done ? "导入完成" : "导入中…";
        setProgress("#import-progress", result.completed ?? result.total, result.total, `成功 ${result.imported}，失败 ${result.failed}`);
      }
      if (done) break;
    }
    $("#import-keys").value = "";
    $("#import-mask").classList.add("hidden");
    await loadAccounts();
    showMsg(`导入完成：成功 ${result.imported}，失败 ${result.failed}`, result.failed ? "err" : "ok");
  } catch (e) {
    showMsg("导入失败: " + e.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = "开始导入";
  }
}

async function exportAccounts() {
  const button = $("#account-export");
  if (button.disabled) return;
  const ids = selectedRows().map(a => a.id);
  if (!ids.length) return;
  if (!ids.every(id => Number.isSafeInteger(id) && id > 0)) {
    return showMsg("账号信息不完整，请刷新页面后重试", "err");
  }

  exportingAccounts = true;
  button.disabled = true;
  button.textContent = "导出中…";
  try {
    const response = await api("/api/accounts/export", "POST", { ids }, true, AbortSignal.timeout(60000));
    const count = Number(response.headers.get("X-Exported-Count"));
    if (!Number.isSafeInteger(count) || count < 1 || count > ids.length) {
      throw new Error("服务返回了无效的导出文件，请稍后重试");
    }

    const url = URL.createObjectURL(await response.blob());
    const link = document.createElement("a");
    link.href = url;
    link.download = "claude2api-session-keys.txt";
    link.hidden = true;
    document.body.appendChild(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);

    const skipped = ids.length - count;
    showMsg(`已导出 ${count} 个账号${skipped ? `，跳过 ${skipped} 个没有可导出 sessionKey 或已不存在的账号` : ""}`, "ok");
  } catch (e) {
    const message = e.name === "TimeoutError" || e.name === "AbortError" ? "请求超时，请稍后重试" : e.message;
    showMsg("导出失败：" + message, "err");
  } finally {
    exportingAccounts = false;
    button.textContent = "导出";
    updateAccountSelection();
  }
}

async function refreshAccount(email, button) {
  button.disabled = true;
  button.textContent = "刷新中…";
  try {
    const r = await api("/api/accounts/refresh", "POST", { email });
    await loadAccounts();
    const status = r.account && statusOf(r.account);
    const failed = status === "expired";
    showMsg(r.removed ? `已移除失效账号 ${email}` : `${email} · ${accountLabels[status]}${failed ? " · " + credentialLabel(r.account) : ""}`, failed ? "err" : "ok");
  } catch (e) {
    showMsg("刷新失败: " + e.message, "err");
  } finally {
    button.disabled = false;
    button.textContent = "刷新";
  }
}

async function refreshAllAccounts() {
  const btn = $("#btn-refresh-all");
  const accounts = ACCOUNTS.filter(a => !a.disabled);
  const count = accounts.length;
  if (!count) return showMsg("当前没有可刷新的账号", "ok");
  btn.disabled = true;
  btn.textContent = "刷新中…";
  let completed = 0;
  setProgress("#refresh-all-progress", 0, count);
  try {
    const results = await Promise.allSettled(accounts.map(async (a) => {
      try { return await api("/api/accounts/refresh", "POST", { email: a.email }); }
      finally { setProgress("#refresh-all-progress", ++completed, count); }
    }));
    const failed = results.filter(r => r.status === "rejected").length;
    const expired = results.filter(r => r.value?.removed || r.value?.account && statusOf(r.value.account) === "expired").length;
    await loadAccounts();
    showMsg(`已检查 ${count - failed} 个账号 · 失效 ${expired}${failed ? ` · 未完成 ${failed}` : ""}`, failed ? "err" : "ok");
  } catch (e) {
    showMsg("一键刷新失败: " + e.message, "err");
  } finally {
    btn.disabled = false;
    btn.textContent = "刷新全部状态";
    $("#refresh-all-progress").classList.add("hidden");
  }
}

async function changeAccounts(action, accounts = null) {
  if (changingAccounts) return;
  const targets = (accounts ?? selectedRows()).filter(a => {
    if (action === "disable") return !a.disabled;
    if (action === "restore") return a.disabled;
    if (action === "delete_expired") return confirmedExpired(a);
    return action === "delete";
  });
  if (!targets.length) return;
  const ids = targets.map(a => a.id);
  if (!ids.every(id => Number.isSafeInteger(id) && id > 0)) {
    return showMsg("账号信息不完整，请刷新页面后重试", "err");
  }
  const [label, hint] = {
    disable: ["禁用", "后续请求和定时检查将跳过这些账号。已开始的请求不会被中断。"],
    restore: ["恢复", "只解除手动禁用。原校验结果和限额仍然生效。"],
    delete: ["删除", "将删除所选账号的本地记录，此操作不可撤销。"],
    delete_expired: ["删除已确认失效", "将清理所有页面中已确认会话失效的账号。保留查询失败和手动禁用的账号。此操作不可撤销。"],
  }[action];
  const target = ids.length === 1 ? targets[0].email : `${ids.length} 个账号`;
  const verb = action === "delete_expired" ? "删除" : label;
  const ok = await confirmDialog(`确定${verb} ${target}？${hint}`,
    { title: label + "账号", okText: "确认" + verb, danger: action.startsWith("delete") });
  if (!ok) return;
  changingAccounts = true;
  renderStats();
  updateAccountSelection();
  let changed = 0;
  try {
    // Leave room for the non-ID parameters on SQLite builds limited to 999.
    for (let start = 0; start < ids.length; start += 900) {
      const batch = ids.slice(start, start + 900);
      const data = await api("/api/accounts/batch", "POST", { action, ids: batch });
      changed += data.changed;
      for (const id of batch) selectedAccounts.delete(id);
    }
    if (accounts === null) selectedAccounts.clear();
    const skipped = ids.length - changed;
    showMsg(`已${verb} ${changed} 个账号${skipped ? `，另有 ${skipped} 个状态已变化或不存在` : ""}`, "ok");
  } catch (e) {
    showMsg(`${label}失败，已确认处理 ${changed} 个。${e.message}`, "err");
  } finally {
    await loadAccounts();
    changingAccounts = false;
    renderStats();
    updateAccountSelection();
    if ($("#model-list-panel").open) loadAccountModels();
  }
}

async function openDetail(email) {
  const a = ACCOUNTS.find((x) => x.email === email);
  if (!a) return;
  const request = ++detailRequest;
  const rows = [
    ["邮箱", a.email],
    [
      "状态",
      accountLabels[statusOf(a)] || statusOf(a),
    ],
    ["校验结果", credentialLabel(a)],
    ["调用状态", a.disabled ? "手动禁用" : statusOf(a) === "expired" ? "已暂停调用" : "按当前权限和限额处理"],
    ["准备操作", activeSetupDenials(a).map(([op]) => `${setupStages[op]}被拒（403）`).join("、") || "未记录有效的拒绝状态"],
    ["组织 UUID", a.org_uuid || "—"],
    ["套餐", accountPlanText(a.subscription_plan)],
    ["套餐可用模型", a.models?.length ? a.models.map((model) => model.id).join("、") : "请刷新账号"],
    ["模型记录时间", a.models_updated_at ? fmtTime(a.models_updated_at) : "暂无记录"],
    ["调用限额", rateLimitText(a) || "未记录有效限额"],
    ["创建时间", fmtTime(a.created_at) || "—"],
    ["已添加", fmtSurvived(a.created_at)],
    ["更新时间", fmtTime(a.updated_at) || "—"],
  ];
  try {
    const query = new URLSearchParams({ account: email, days: 0, group: "model", offset: 0, limit: 10, timezone_offset: new Date().getTimezoneOffset() });
    const { usage } = await api(`/api/usage?${query}`);
    const stats = usage.summary;
    rows.push(["累计对话", stats.requests.toLocaleString("zh-CN")], ["输入 Token（估算）", stats.input_tokens.toLocaleString("zh-CN")], ["回答与工具（估算）", stats.output_tokens.toLocaleString("zh-CN")], ["可见思考（估算）", stats.thinking_tokens.toLocaleString("zh-CN")], ["缓存用量", "未提供"]);
  } catch (error) {
    rows.push(["累计用量", `读取失败：${error.message}`]);
  }
  if (detailRequest !== request) return;

  const info = rows
    .map(
      ([k, v]) =>
        `<div class="dl-row"><span class="dl-key">${esc(k)}</span><span class="dl-val mono usage-window${k === "套餐可用模型" ? " model-list" : ""}">${k === "套餐可用模型" && a.models?.length ? a.models.map((model) => `<span class="model-pill model-icon-label">${esc(model.id)}</span>`).join("") : esc(v)}</span></div>`,
    )
    .join("");

  $("#detail-title").textContent = "账号详情";
  detailAccount = email;
  $("#detail-body").innerHTML = `
    <div class="account-detail-usage">
      <div><strong>5 小时用量</strong><div class="usage-window" data-usage-window="5h"></div></div>
      <div><strong>7 天用量</strong><div class="usage-window" data-usage-window="7d"></div></div>
    </div>
    <div class="detail-info">${info}</div>`;
  updateDetailUsage();
  $("#detail-mask").classList.remove("hidden");
}

function updateDetailUsage() {
  if (!detailAccount) return;
  const a = ACCOUNTS.find((account) => account.email === detailAccount);
  if (!a) return;
  for (const node of $("#detail-body").querySelectorAll("[data-usage-window]")) {
    node.textContent = usageWindowText(a, node.dataset.usageWindow);
  }
}

function closeDetail() {
  detailAccount = "";
  detailRequest++;
  $("#detail-mask").classList.add("hidden");
}

let configState = "idle";

function configChanges() {
  const changed = {};
  for (const k of CONFIG_FIELDS) {
    const el = $("#cfg-" + k);
    if (el.value !== el.dataset.savedValue) changed[k] = el.value;
  }
  return changed;
}

function showConfigState() {
  const dirty = configState === "ready" && Object.keys(configChanges()).length > 0;
  $("#btn-cfg-save").disabled = !dirty;
  $("#cfg-status").textContent = {
    loading: "正在读取设置…", saving: "正在保存…", failed: "设置读取失败，请重新打开此页",
    ready: dirty ? "有尚未保存的修改" : "设置已同步",
  }[configState];
  for (const key of CONFIG_FIELDS) {
    const el = $("#cfg-" + key);
    const locked = configState !== "ready";
    if (el.tomselect) {
      if (locked) el.tomselect.disable();
      else el.tomselect.enable();
    } else el.disabled = locked;
  }
}

function applyConfig(config) {
  for (const k of CONFIG_FIELDS) {
    const el = $("#cfg-" + k);
    const value = String(config[k] ?? CONFIG_DEFAULTS[k] ?? "");
    if (el.tomselect) el.tomselect.setValue(value, true);
    else el.value = value;
    el.dataset.savedValue = el.value;
  }
  configState = "ready";
}

async function loadTaskModels() {
  const list = $("#cfg-models");
  const status = $("#cfg-models-status");
  status.textContent = "正在读取可用模型…";
  try {
    const names = modelNames(await fetchModels());
    list.replaceChildren(...names.map(id => new Option(id, id)));
    status.textContent = names.length ? "" : "暂无可用模型，可以手动输入模型 ID。";
  } catch {
    status.textContent = "模型列表读取失败，可以手动输入模型 ID。";
  }
}

async function loadConfig() {
  if (configState === "loading" || configState === "saving" ||
      (configState === "ready" && Object.keys(configChanges()).length)) return;
  configState = "loading";
  showConfigState();
  loadTaskModels();
  try {
    const data = await api("/api/config");
    applyConfig(data.config);
  } catch (e) {
    configState = "failed";
    showMsg("加载配置失败：" + e.message, "err");
  }
  showConfigState();
}

async function saveConfig() {
  if (configState !== "ready") return;
  for (const k of CONFIG_FIELDS) {
    if (!$("#cfg-" + k).reportValidity()) return;
  }
  const patch = configChanges();
  if (!Object.keys(patch).length) return;
  configState = "saving";
  showConfigState();
  try {
    const data = await api("/api/config", "POST", patch);
    applyConfig(data.config);
    const different = Object.entries(patch).some(([key, value]) => $("#cfg-" + key).value !== value.trim());
    showMsg(different ? "部分设置受部署配置限制，已显示实际生效值" : "设置已保存", different ? "err" : "ok");
  } catch (e) {
    configState = "ready";
    showMsg("保存设置失败：" + e.message, "err");
  }
  showConfigState();
}

async function checkConnection() {
  const btn = $("#btn-connection-check");
  const result = $("#connection-check-result");
  btn.disabled = true;
  result.textContent = "正在检查隧道、数据库和上游连接，最多约 25 秒…";
  try {
    const data = await api("/api/diagnostics");
    result.innerHTML = [
      ["Cloudflare 隧道", data.tunnel], ["数据库", data.database], ["Claude 上游", data.upstream],
    ].filter(([, probe]) => probe).map(([name, probe]) => `<p><b>${esc(name)}</b>：${esc(probe.message)}${probe.http_status ? ` · HTTP ${Number(probe.http_status)}` : ""} · ${Number(probe.duration_ms)} ms</p>`).join("") + `<p>${esc(data.artifacts)}</p>`;
  } catch (e) {
    result.textContent = "诊断请求失败：" + e.message;
  } finally {
    btn.disabled = false;
  }
}

let chatHistory = [];
let chatSession;
let chatImages = [];
let chatController;
let chatModelRequest = 0;
let loadingImages = 0;

function renderMarkdown(value) {
  let s = esc(value || "");
  s = s.replace(
    /```([\w-]*)\n?([\s\S]*?)```/g,
    (_, lang, code) => `<pre class="md-code"><code>${code}</code></pre>`,
  );
  s = s.replace(/`([^`]+)`/g, "<code>$1</code>");
  s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
  s = s.replace(
    /\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g,
    '<a href="$2" target="_blank" rel="noreferrer">$1</a>',
  );
  return s.replace(/\n/g, "<br>");
}

function showChatBusy(busy) {
  $("#btn-test-send").classList.toggle("hidden", busy);
  $("#btn-test-stop").classList.toggle("hidden", !busy);
}

// Update only the current turn. Earlier bubbles, selections and open summaries
// stay in the DOM while more text arrives.
function appendChatTurn(message, images, model, effort) {
  const box = $("#chat-messages");
  box.querySelector(".chat-empty")?.remove();
  const imgs = images.map(x => `<img class="chat-image" src="${esc(x.url)}" alt="${esc(x.name)}">`).join("");
  box.insertAdjacentHTML("beforeend", `
    <div class="chat-row user">
      <div class="chat-avatar">你</div>
      <div class="chat-bubble">${imgs}<div class="chat-text">${esc(message)}</div></div>
    </div>
    <div class="chat-row assistant">
      <div class="chat-avatar"><img src="/static/claude.svg" alt="Claude"></div>
      <div class="chat-bubble">
        <div class="chat-reply-meta">${esc(model)} · ${esc(effort)} <button type="button" class="btn-link hidden">复制回答</button></div>
        <details class="chat-thinking hidden"><summary>可见思考摘要</summary><div></div></details>
        <div class="chat-text">等待响应…</div>
        <div class="chat-error"></div>
      </div>
    </div>`);
  const row = box.lastElementChild;
  const answer = row.querySelector(".chat-text");
  const summary = row.querySelector(".chat-thinking");
  const copy = row.querySelector("button");
  box.scrollTop = box.scrollHeight;
  return (text, reasoning, failure, finished) => {
    const follow = box.scrollHeight - box.clientHeight - box.scrollTop < 64;
    if (reasoning) {
      summary.classList.remove("hidden");
      summary.querySelector("div").textContent = reasoning;
    }
    answer.innerHTML = text ? renderMarkdown(text) : finished ? "" : reasoning ? "思考中…" : "等待响应…";
    if (failure) row.querySelector(".chat-error").textContent = failure;
    if (finished && text) {
      copy.classList.remove("hidden");
      copy.onclick = async () => {
        try { await navigator.clipboard.writeText(text); showMsg("回答已复制", "ok"); }
        catch { showMsg("复制失败，请手动选择回答正文", "err"); }
      };
    }
    if (follow) box.scrollTop = box.scrollHeight;
  };
}

async function loadChatModels() {
  const select = $("#test-model");
  const ticket = ++chatModelRequest;
  const previous = select.value || readPreference("chat.model");
  $("#btn-test-send").disabled = true;
  try {
    if (typeof TomSelect !== "function") {
      const names = modelNames(await fetchModels());
      if (ticket !== chatModelRequest) return;
      let list = $("#chat-model-options");
      if (!list) {
        list = document.createElement("datalist");
        list.id = "chat-model-options";
        select.after(list);
        select.setAttribute("list", list.id);
      }
      list.innerHTML = names.map((id) => `<option value="${esc(id)}"></option>`).join("");
      select.value = names.includes(previous) ? previous : names[0] || "";
      select.disabled = !names.length;
      select.placeholder = names.length ? "选择或输入模型" : "暂无可用模型";
      return;
    }
    if (!select.tomselect) new TomSelect(select, {
      maxItems: 1,
      valueField: "id",
      labelField: "id",
      searchField: "id",
      placeholder: "选择模型",
      onInitialize() { this.control_input.setAttribute("aria-label", "选择模型"); },
      render: {
        item: (model, escape) => `<div class="model-icon-label" title="${escape(model.id)}"><span>${escape(model.id)}</span></div>`,
        option: (model, escape) => `<div class="model-icon-label" title="${escape(model.id)}"><span>${escape(model.id)}</span></div>`,
        no_results: () => '<div class="no-results">没有匹配的模型</div>',
      },
    });
    const picker = select.tomselect;
    picker.disable();
    const names = modelNames(await fetchModels());
    if (ticket !== chatModelRequest) return;
    picker.clear(true);
    picker.clearOptions();
    picker.addOptions(names.map((id) => ({ id })));
    picker.settings.placeholder = names.length ? "选择模型" : "暂无可用模型";
    if (names.length) {
      picker.setValue(names.includes(previous) ? previous : names[0], true);
      picker.enable();
    }
    picker.inputState();
  } catch (e) {
    if (ticket !== chatModelRequest) return;
    select.value = "";
    select.placeholder = "加载失败";
    if (select.tomselect) {
      select.tomselect.clear();
      select.tomselect.settings.placeholder = "加载失败";
      select.tomselect.inputState();
    }
    showMsg("加载模型失败: " + e.message, "err");
  } finally {
    if (ticket === chatModelRequest) $("#btn-test-send").disabled = select.disabled;
  }
}

async function readChatImages(files) {
  const target = chatImages;
  loadingImages++;
  try {
    for (const file of Array.from(files)) {
      if (!["image/png", "image/jpeg", "image/gif", "image/webp"].includes(file.type) || !file.size || file.size > 20 * 1024 * 1024) {
        showMsg("请选择单张不超过 20 MB 的 PNG、JPEG、GIF 或 WebP 图片", "err");
        continue;
      }
      const data = await new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(reader.result);
        reader.onerror = reject;
        reader.readAsDataURL(file);
      });
      if (target !== chatImages) return;
      target.push({ name: file.name, url: data });
    }
  } catch {
    showMsg("图片读取失败，请重新选择", "err");
  } finally {
    if (target === chatImages) {
      loadingImages--;
      renderChatImages();
    }
  }
}

function renderChatImages() {
  $("#chat-attachments").innerHTML = chatImages
    .map(
      (x, i) =>
        `<span class="chat-attachment"><img src="${esc(x.url)}" alt="${esc(x.name)}"><button type="button" aria-label="移除图片 ${i + 1}" data-index="${i}">×</button></span>`,
    )
    .join("");
}

function chatFailure(data, status, headerID) {
  const error = data?.error;
  const id = error?.request_id || data?.request_id || headerID;
  const code = error?.status || status;
  const reason = error?.message || error?.type || "流式请求失败";
  return new Error([code ? `HTTP ${code}` : "", reason, id].filter(Boolean).join(" · "));
}

// A dropped stream may contain valid partial text. Keep it on screen, but
// never treat a bare EOF or the local diagnostic as an assistant answer.
async function readChatStream(response, append) {
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  const requestID = response.headers.get("request-id");
  let buffer = "";
  let reason;
  let nativeReason;
  try {
    for (;;) {
      const { value, done } = await reader.read();
      buffer += decoder.decode(value, { stream: !done });
      const events = buffer.split(/\r?\n\r?\n/);
      buffer = events.pop();
      for (const event of events) {
        const raw = event.split(/\r?\n/).filter(line => line.startsWith("data:"))
          .map(line => line.slice(5).trimStart()).join("\n").trim();
        if (!raw) continue;
        if (raw === "[DONE]") {
          if (!reason) throw new Error("流已结束，缺少结束原因");
          if (reason === "length") throw new Error(nativeReason === "tool_use_limit" ? "达到上游工具次数上限" : "输出达到上限，回答不完整");
          if (reason !== "stop") throw new Error(`回答未正常结束（${reason}）`);
          return;
        }
        const data = JSON.parse(raw);
        if (data.error) throw chatFailure(data, null, requestID);
        const choice = data.choices?.[0];
        if (choice?.finish_reason) reason = choice.finish_reason;
        if (choice?.delta?.native_stop_reason) nativeReason = choice.delta.native_stop_reason;
        const delta = choice?.delta;
        if (delta?.content || delta?.reasoning_content) append(delta.content || "", delta.reasoning_content || "");
      }
      if (done) throw new Error("连接中断，未收到流结束标记");
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

async function sendTestChat() {
  if (chatController || $("#btn-test-send").disabled) return;
  if (loadingImages) return showMsg("图片正在读取，请稍后发送");
  const model = $("#test-model").value;
  if (!model) return showMsg("请先选择可用模型", "err");
  const key = authToken;
  const message = $("#test-message").value.trim();
  if (!message) {
    showMsg("请输入测试消息", "err");
    return;
  }
  const effort = $("#test-effort").value;
  const hint = $("#test-hint");
  showChatBusy(true);
  hint.textContent = "请求中…";
  const content = [
    { type: "text", text: message },
    ...chatImages.map((x) => ({
      type: "image_url",
      image_url: { url: x.url },
    })),
  ];
  const controller = chatController = new AbortController();
  const user = { role: "user", content };
  const updateReply = appendChatTurn(message, chatImages, model, effort);
  let answer = "", reasoning = "", failure = "";
  const render = () => updateReply(answer, reasoning, failure, chatController !== controller);
  $("#test-message").value = "";
  chatImages = [];
  $("#chat-attachments").innerHTML = "";
  const started = performance.now();
  let frame;
  try {
    const previous = chatSession?.model === model ? chatSession.id : undefined;
    chatSession = undefined;
    const send = (id) => fetch("/v1/chat/completions", {
      method: "POST",
      signal: controller.signal,
      headers: {
        "Content-Type": "application/json",
        Authorization: "Bearer " + key,
        ...(id ? { "X-Native-Session-ID": id } : {}),
      },
      body: JSON.stringify({
        model,
        stream: true,
        reasoning_effort: effort,
        messages: id ? [user] : [...chatHistory, user],
      }),
    });
    let res = await send(previous);
    // Replay history only when lookup failed before dispatch. Never retry
    // a partial response, quota pause, or an unconfirmed generation.
    if (previous && res.status === 422 && res.headers.get("X-Native-Error") === "native_session_lost" &&
        !res.headers.has("X-Native-Session-ID") && !res.headers.has("X-Native-Original-Request-ID")) {
      await res.body?.cancel().catch(() => {});
      controller.signal.throwIfAborted();
      res = await send();
    }
    if (!res.ok) {
      const data = await res.json().catch(() => ({}));
      throw chatFailure(data, res.status, res.headers.get("request-id"));
    }
    await readChatStream(res, (text, summary) => {
      if (chatController !== controller) return;
      answer += text;
      reasoning += summary;
      if (frame == null) frame = requestAnimationFrame(() => {
        frame = undefined;
        if (chatController === controller) render();
      });
    });
    if (chatController !== controller) return;
    controller.signal.throwIfAborted();
    if (!answer) throw new Error("未收到回答正文");
    const id = res.headers.get("X-Native-Session-ID");
    if (id) chatSession = { id, model };
    chatHistory.push(user, { role: "assistant", content: answer });
    hint.textContent = `第 ${chatHistory.length / 2} 轮 · 耗时 ${((performance.now() - started) / 1000).toFixed(1)} 秒`;
  } catch (e) {
    if (chatController !== controller) return;
    failure = controller.signal.aborted ? "已停止生成" : e.message;
    hint.textContent = "本轮未完成，不计入后续对话";
  } finally {
    if (frame != null) cancelAnimationFrame(frame);
    if (chatController === controller) {
      chatController = undefined;
      showChatBusy(false);
      render();
    }
  }
}

function switchPage(name) {
  if (currentRole !== "admin" && name !== "pool") return;
  document
    .querySelectorAll(".nav-item")
    .forEach((b) => b.classList.toggle("active", b.dataset.page === (name === "log-detail" ? "logs" : name)));
  document
    .querySelectorAll(".page")
    .forEach((p) => p.classList.toggle("hidden", p.id !== "page-" + name));
  if (name === "api") loadAPIDocs();
  if (name === "chat") loadChatModels();
  if (name === "accounts") refreshAccountsPage();
  if (name === "overview") overview.load();
  if (name === "pool") pool.load();
  if (name === "system") loadConfig();
  if (name === "keys") loadKeys();
  else {
    ++keyRequest;
    keyValues.clear();
    $("#key-value").value = "";
  }
  const nav = $(".nav-item.active");
  if (nav && window.matchMedia("(max-width: 720px)").matches) {
    const menu = $("#nav");
    menu.scrollLeft += nav.getBoundingClientRect().left - menu.getBoundingClientRect().left - 12;
  }
  document.title = "Claude2API · " + (name === "log-detail" ? "调用详情" : nav?.textContent.trim() || "后台");
  watchLogs(name === "logs");
}

const keyValues = new Map();
let keyRequest = 0;
async function loadKeys() {
  const ticket = ++keyRequest;
  const body = $("#keys-body");
  keyValues.clear();
  body.innerHTML = '<tr><td colspan="5" class="empty">读取中…</td></tr>';
  try {
    const data = await api("/api/keys");
    if (ticket !== keyRequest) return;
    const keys = data.keys || [];
    for (const item of keys) keyValues.set(String(item.id), item.key);
    if (!keys.length) {
      body.innerHTML = '<tr><td colspan="5" class="empty">暂无访问密钥</td></tr>';
      return;
    }
    body.innerHTML = keys
      .map(
        (k, i) => `
      <tr data-id="${k.id}">
        <td>${i + 1}</td>
        <td>${esc(k.name || "—")}</td>
        <td><div class="key-cell"><span class="k">••••••••${k.key.length > 8 ? esc(k.key.slice(-4)) : ""}</span>
          <button class="btn-sm act-copy">复制</button></div></td>
        <td class="mono">${esc(fmtTime(k.created_at) || "—")}</td>
        <td><button class="btn-sm btn-danger act-key-del">删除</button></td>
      </tr>`,
      )
      .join("");
  } catch (e) {
    body.innerHTML = `<tr><td colspan="5" class="empty">加载失败：${esc(e.message)}</td></tr>`;
  }
}

async function createKey() {
  const name = $("#key-name").value.trim();
  const value = $("#key-value").value.trim();
  $("#btn-key-create").disabled = true;
  try {
    await api("/api/keys", "POST", { name, key: value });
    $("#key-name").value = "";
    $("#key-value").value = "";
    await loadKeys();
    showMsg("密钥已创建", "ok");
  } catch (e) {
    showMsg("创建密钥失败: " + e.message, "err");
  } finally {
    $("#btn-key-create").disabled = false;
  }
}

async function deleteKey(id) {
  const ok = await confirmDialog(
    "确认删除该密钥？删除后使用它的用户将无法访问号池。",
    { title: "删除密钥" },
  );
  if (!ok) return;
  try {
    await api("/api/keys/delete", "POST", { id: Number(id) });
    await loadKeys();
    showMsg("密钥已删除", "ok");
  } catch (e) {
    showMsg("删除密钥失败: " + e.message, "err");
  }
}

let logsPage = 1;
let logsPageSize = Number($("#logs-page-size").value) || 10;
let logsTotal = 0;
const logsAutoKey = "claude2api.logs.autoRefresh";
const logsAuto = $("#logs-auto");
const logFilters = $("#log-filters");
let logTimer, logFilterTimer;
let logsRequest = 0;
let logsPending = false;
let livePending = false;
let logsRevision;
let logQuery = "";
try { logsAuto.checked = localStorage.getItem(logsAutoKey) === "1"; }
catch { logsAuto.checked = false; }
let detailRequestID = 0;
const fmtSeconds = (ms) => ms ? `${(ms / 1000).toFixed(2)} s` : "—";
const logNumbers = new Intl.NumberFormat("zh-CN");

function fmtLogDuration(ms) {
  const seconds = Math.floor(ms / 1000);
  return seconds >= 60 ? `${Math.floor(seconds / 60)}m ${seconds % 60}s` : fmtSeconds(ms);
}

const handoffStageTitles = {
  web_tool_resume_opening: "等待原会话返回可验证的新内容",
  opening: "正在连接接手账号",
  reading_record: "等待接手账号读取恢复记录",
  submitting_record: "正在提交恢复记录分页",
  recovery_page_accepted: "当前分页已接收，等待读取后续分页",
  waiting_for_output: "恢复记录已接收，等待新输出",
  candidate_thinking: "候选模型正在思考",
  candidate_thinking_done: "候选思考块已结束，等待输出",
  candidate_content: "正在校验候选输出",
};

const logRequestKinds = {
  claude_agent: "Claude Agent SDK 子代理",
  claude_code_turn: "Claude Code 主调用",
  claude_code_web_search: "Claude Code 网页搜索",
  claude_code_web_fetch: "Claude Code 网页摘要",
  permission_check: "Auto Mode 权限审查",
  session_title: "会话标题",
  session_name: "会话短名称",
  workflow_agent: "Workflow 子代理",
};

const logContinuationModes = {
  same_conversation: "原网页会话内续接",
  tool_evidence: "证据续接 · 新网页会话",
  native_fork: "旧版原生历史分支",
  native_pending_fork: "旧版待回执分支",
};

const logTimelineStages = {
  review_retry_wait: "权限审查在生成前被拒，上游允许重试，等待后仅在原会话重试一次",
  stale_tool_result: "回执不属于当前待处理调用，未提交。原工具",
  current_tool_pending: "原生成仍在等待回执。当前工具",
  web_tool_history_verified: "已按调用 ID、参数和结果核对先前的网页工具",
  web_tool_observed: "网页内部调用，未交给客户端",
  web_tool_error: "网页内部工具返回错误",
  workflow_reply_only: "此 Workflow 步骤只需回复，已收起普通工具，保留已声明的结构化返回通道",
  workflow_tool_blocked: "上游在仅需回复的步骤中请求了额外工具，网关已停止交付",
  client_tools_deferred: "客户端在工具执行期间新增了工具，下一次打开网页生成时更新工具列表",
  account_setup_denied: "账号准备阶段被上游拒绝",
  tool_receiver_denied: "原会话回执接口拒绝访问",
  quota_observed: "上游返回限制信号",
  saved_stop_pending: "暂未读到本轮助手的结束原因，正在复查原会话",
  saved_stop_usage_limit: "原会话已确认本轮因用量耗尽而中断",
  saved_stop_unconfirmed: "复查未能确认本轮助手的结束原因",
  source_usage_limit_verified: "已核实上轮限额中断和工具回执，可为新消息准备续接",
  source_quota_cached: "原账号已在限额期，跳过原账号生成请求",
  source_history_verified: "已核实原会话分支、结束状态和工具记录",
  pending_tool_delivery_failed: "回退响应交付失败，已请求停止未交付的工具调用",
  output_limit_observed: "上游输出上限耗尽且未返回内容",
  tool_timeout_snapshot_pending: "原助理消息尚未保存，停止对应生成后复查",
  tool_timeout_verified: "已核实上游工具回执等待超时",
  native_fork_denied: "旧版分叉未获授权，转为核验原会话记录",
  recovery_start: "恢复证据已整理",
  opening: "开始连接候选会话",
  reading_record: "上游生成已确认，等待读取记录",
  submitting_record: "正在提交恢复记录分页",
  recovery_page_accepted: "恢复记录分页已接收",
  recovery_image_accepted: "已按需读取并确认一张历史原图",
  recovery_throttle_wait: "生成请求被限流，等待上游指定的时间后在原会话重试一次",
  recovery_page_size_fallback: "上游拒绝合并回执，切换到兼容分页",
  recovery_pool_unavailable: "当前没有可接手的候选账号",
  recovery_attempts_exhausted: "本次换号已达到候选尝试上限",
  recovery_web_tool_blocked: "拦截到未注册的网页工具，正在核实是否已执行",
  web_approval_wait: "等待网页工具返回或确认是否需要授权",
  web_approval_declined: "网关按策略拒绝网页授权，未向用户弹窗。上游可能显示为“用户拒绝”",
  web_approval_list_once: "网关允许列出一次公开 MCP 资源目录，本次授权不含读取内容",
  web_approval_once: "按部署配置批准一次只读资源查询",
  web_approval_already_resolved: "网页授权已失效或由其他页面处理，正在核对工具结果",
  web_approval_unconfirmed: "未能确认授权应答，等待原流返回，不重复提交",
  web_tool_snapshot_pending: "停止请求已确认，等待原助手消息保存",
  web_tool_stop_pending: "原助手消息已保存，等待停止状态更新",
  web_tool_stop_verified: "已核实原生成停止、工具回执和已发送正文",
  web_tool_resume_opening: "从已核实的位置续接原网页会话",
  web_tool_resume_rejected: "上游拒绝在原会话续接，转入证据核验",
  web_tool_resumed: "原会话已续接并验证新增内容",
  unavailable_tool_corrected: "已回报不可用工具，请求上游纠正",
  duplicate_tool_not_executed: "已向上游报告重复动作未执行",
  pending_read_response_replayed: "已补发尚待回执的原读取工具响应",
  pending_tool_response_transferred: "待交付工具转至匹配的非流式回退请求",
  pending_tool_response_delivered: "非流式回退首次交付原工具调用",
  waiting_for_output: "上游已接收恢复回执",
  candidate_thinking: "开始收到候选思考块",
  candidate_content: "开始收到候选正文或工具块",
  candidate_verified: "候选输出已验证",
  candidate_unverified: "候选未通过验证",
  recovery_blocked: "证据续接未能启动或确认",
  web_shell_unverified: "网页沙箱 Bash 的执行状态无法确认，未在本地重放",
  web_tool_unverified: "网页工具状态无法安全还原，未在本地重放",
  tool_result_system_update: "上游已接收工具回执及单独附带的客户端更新",
  cli_context_adapted: "已处理 Claude Code 的独立提醒或模式更新",
  cli_control_result: "已识别 Claude Code 固定控制回执，按实际状态转述",
  cli_tool_companion: "已将技能说明或协调消息与用户发言分开标注",
  separate_user_turn: "已确认工具回执并停止原生成，后续用户消息独立提交",
};

const logSetupAccountChecks = {
  account_check_session_rejected: "同账号查询返回 401",
  account_check_forbidden: "同账号只读查询也返回 403",
  account_check_unconfirmed: "账号查询未能确认当前状态",
  account_check_identity_mismatch: "查询返回的账号与入池记录不符",
  account_check_organization_unconfirmed: "无法确认入池组织的会籍",
  account_check_organization_matched: "账号身份和组织会籍匹配，准备操作被拒",
  account_check_organization_missing: "账号结果未列出入池组织",
};

function logSetupDenial(log) {
  if (log.success || log.status_code !== 403 || log.source === "mirror" || log.native_diagnostics?.web_generation) return "";
  const d = log.native_diagnostics;
  const stage = d?.setup_denied_stage || logErrorFields(log)?.upstream_stage;
  if (stage && Object.hasOwn(setupStages, stage)) return setupStages[stage];
  // Earlier versions only recorded a timeline. Never infer this from a
  // 403 alone, or from a prior setup failure followed by a generation.
  const last = d?.timeline?.at(-1);
  if (!d?.web_generation && !log.first_upstream_ms && !log.continuation_phase &&
      log.error?.startsWith("upstream_access_denied:") && last?.stage === "account_setup_denied" &&
      last.status === 403 && Object.hasOwn(setupStages, last.phase)) return setupStages[last.phase];
  return "";
}

function skippedSourceGeneration(log) {
  return log.quota_phase === "before_generation" && log.upstream_quota_observed === false &&
    (log.cause_code === "native_account_rate_limited" || log.native_diagnostics?.timeline?.some(e => e.stage === "source_quota_cached"));
}

function logUsageState(log) {
  if (log.success) return "";
  const d = log.native_diagnostics;
  if (logSetupDenial(log) || logIngressFailure(log) || log.error?.startsWith("native_result_replayed:")) return "未生成";
  if (log.original_request_id && d?.previous_failure) return "沿用原失败";
  if (log.quota_phase === "before_generation" && !log.handoff_attempts && !d?.web_generation &&
      (skippedSourceGeneration(log) || d?.timeline?.some(e => e.stage === "quota_observed" && e.limit_stage === "completion"))) return "未生成";
  if (log.stream && (d?.delivery?.chat_text_bytes || d?.delivery?.reasoning_bytes || d?.first_client_ms ||
      log.first_reasoning_ms || log.first_text_ms || log.first_tool_ms)) return "流未完成";
  return log.input_tokens || log.output_tokens || log.thinking_tokens ? "" : "用量未知";
}

const logRecoveryReasons = {
  recovery_rate_limited: "上游限流范围未确认，已停止连续换号",
  recovery_disabled: "部署配置未启用证据续接",
  request_cancelled: "请求已取消或超时",
  source_stop_unconfirmed: "无法确认原上游生成已停止",
  web_tool_snapshot_pending: "复查结束时仍未读到原助手消息",
  web_tool_stop_pending: "复查结束时仍未确认原生成停止",
  web_tool_resume_unconfirmed: "未能确认原会话生成了可安全交付的新内容",
  web_tool_retry_exhausted: "原会话已纠正过一次，再次选中网页工具",
  native_recovery_web_tool_blocked: "上游选中了客户端执行范围外的网页工具",
  native_fork_tool_replay_blocked: "续接时拦截了已交付过的工具动作",
  native_fork_tool_history_unavailable: "无法核实续接后的工具是否重复",
  web_tool_execution_unverified: "无法确认网页工具未执行或原回执尾部未改变",
  web_tool_history_mismatch: "已保存的网页调用、参数或结果与生成流不一致",
  web_tool_in_snapshot: "原会话保留了被拦截的工具 ID，无法排除已经执行",
  web_tool_text_mismatch: "停止后保存的正文与已交付内容不一致",
  web_tool_receipt_mismatch: "已保存的工具结果与已提交回执不一致或无法完整核实",
  receipt_delivery_unconfirmed: "当前回执阶段不满足证据续接条件",
  receipts_unavailable: "缺少已确认的工具回执",
  client_tool_pending: "仍有客户端工具等待回执",
  server_tool_pending: "仍有上游工具未完成",
  container_not_transferable: "活动容器不能通过证据迁移",
  web_history_truncated: "网页工具历史超过保留上限",
  web_history_invalid: "网页工具历史配对异常",
  web_history_incomplete: "缺少完整网页工具调用或结果",
  web_tool_state_not_portable: "无法确认网页工具或沙箱状态可安全迁移，已暂停以防重复执行",
  web_tool_result_not_text: "网页工具结果包含不可迁移内容",
  server_tool_state_not_portable: "服务端工具状态不可迁移",
  context_or_receipts_unverified: "上下文或回执不完整、未确认或超过上限",
  recovery_task_unavailable: "缺少原任务内容",
  recovery_request_limit: "原请求超过保留上限且恢复时原文已不可用",
  recovery_receipts_limit: "工具回执超过保留大小或条数上限",
  recovery_request_invalid: "原请求无法完整解析",
  recovery_tool_call_unavailable: "缺少完整工具调用参数",
  receipt_source_mismatch: "最后回执与当前账号或会话不匹配",
  unfinished_tool_output: "上游工具参数尚未完整生成",
  unsupported_recovery_output: "输出包含无法安全迁移的内容块",
  recovery_record_invalid: "恢复记录无法完整解析",
  recovery_record_too_deep: "恢复记录嵌套过深",
  recovery_text_limit: "去除图片重复数据后，恢复文本仍超过 4 MiB",
  recovery_media_limit: "去重后的原始图片超过 8 MiB 或 32 张上限",
  recovery_media_unavailable: "缺少可迁移的原始图片内容",
  tool_timeout_unverified: "404 未能与原工具的上游超时记录匹配",
  tool_timeout_source_active: "工具接收端已超时，原生成尚未确认停止",
  tool_timeout_source_unstored: "停止后仍无法读取原助理消息",
  tool_timeout_terminal_output: "接收端超时后原生成已结束，并留有后续输出",
  tool_timeout_tail_unverified: "接收端超时后的内容或工具动作未能完整核实",
  source_snapshot_unavailable: "无法读取并验证原会话快照",
  source_branch_advanced: "原会话分支已推进，拒绝恢复旧状态",
  source_history_incomplete: "原会话历史或工具配对不完整",
  source_recovery_record_invalid: "先前的恢复记录分页、回执或调用无法完整验证",
  source_state_not_portable: "原会话依赖无法验证的上游状态",
  source_image_digest_mismatch: "图片内容与确认过的原图指纹不一致，已停止交付",
  source_tool_use_limit: "上轮达到工具次数上限，缺少可核实的结束记录或独立新请求",
  native_fork_active_turn: "旧版分叉未识别到已结束的上游回合",
  source_media_not_portable: "原会话包含无法验证的附件或内容",
  source_media_unavailable: "原会话图片读取失败或超时",
  source_turn_not_complete: "原会话尚未形成完整结束点",
  source_usage_limit_incomplete: "上轮因用量耗尽而中断，缺少可核实的历史或独立的新消息",
  native_fork_permission: "目标账号无权复制原会话",
  recovery_tool_name_conflict: "恢复工具名称与客户端工具冲突",
  required_tools_unavailable: "候选无法提供所需工具",
  tool_history_unavailable: "无法验证已执行动作是否重复",
  account_list_unavailable: "无法读取同池账号",
  no_eligible_target: "同池没有可用候选账号",
  native_accounts_busy: "其他可用账号的生成名额都在使用中",
  native_accounts_cooling_down: "其他账号暂处于冷却期",
  native_quota_exceeded: "其他可用账号尚未恢复额度",
  native_account_setup_denied: "其他账号暂时无法创建所需的会话",
  native_models_unsynced: "账号的模型列表尚未同步",
  native_model_unavailable: "其他账号不支持当前模型",
  native_accounts_unusable: "其他账号的会话不可用",
  upstream_rate_limited: "接手账号也触发了上游限额",
  native_account_rate_limited: "选定的接手账号已进入限额等待期",
  manager_stopped: "服务正在停止",
  close_after_turn: "调用要求本轮结束后关闭会话",
};

function logBufferedOutput(log) {
  return log.stream && (log.native_diagnostics?.buffered_output ||
    log.continuation_mode === "tool_evidence" || log.continuation_mode === "native_fork" || log.continuation_mode === "same_conversation");
}

// Older gateways reported a read failure as a JSON error and defaulted
// stream to false. The body was never parsed, so the mode is unknown.
function logIngressFailure(log) {
  const failure = log.native_diagnostics?.ingress?.failure;
  if (failure) return failure;
  if (!log.model && log.status_code === 400 && logErrorFields(log)?.message === "无效请求体: unexpected EOF") return "request_body_incomplete";
  return "";
}

function logIngressDetails(log) {
  const entry = log.native_diagnostics?.ingress;
  if (!entry) return "";
  const length = entry.declared_bytes < 0 ? "未声明长度" : `声明 ${logNumbers.format(entry.declared_bytes)} 字节`;
  const received = `已读 ${logNumbers.format(entry.received_bytes)} 字节`;
  const elapsed = entry.elapsed_ms < 1 ? "不足 1 ms" : `${logNumbers.format(entry.elapsed_ms)} ms`;
  const read = entry.read_ms < 1 ? "不足 1 ms" : `${logNumbers.format(entry.read_ms)} ms`;
  const start = new Date(entry.started_at);
  const precise = date => `${fmtTime(date)}.${String(date.getMilliseconds()).padStart(3, "0")}`;
  const local = precise(start);
  const finish = Number.isFinite(entry.elapsed_ms) && Number.isFinite(start.getTime())
    ? logMeta("网关结束时间", precise(new Date(start.getTime() + entry.elapsed_ms)), "按网关开始时间和总耗时计算，精度约 1 ms")
    : "";
  return logMeta("网关开始处理", local, "浏览器本地时间，收到请求头后开始计时") + finish +
    (entry.railway_request_id ? logMeta("Railway 请求 ID", entry.railway_request_id, "来自入口请求头，可与平台 HTTP 日志核对") : "") +
    logMeta("网关总耗时", elapsed, "从进入网关到处理结束，含请求体读取") +
    logMeta("读取请求体", read, `${received} · ${length}`) +
    (entry.failure ? logMeta("转发前终止", entry.failure, "未向模型提交本次请求") : "");
}

function streamDeliveryDetails(log) {
  const d = log.native_diagnostics;
  const delivery = d?.delivery;
  const total = d?.ingress?.elapsed_ms;
  const edge = d?.ingress?.railway_request_id;
  let details = "";
  if (delivery) {
    const last = delivery.last_flush_ms ? fmtSeconds((d.ingress?.before_native_ms ?? 0) + delivery.last_flush_ms) : "无";
    details += logMeta("网关流式写出", `${logNumbers.format(delivery.frames)} 帧 · ${logNumbers.format(delivery.bytes)} 字节`,
      `末次成功刷新 ${last}，含协议帧和心跳。网关写出不保证客户端已接收。${delivery.write_failed ? "后续写出失败。" : ""}`);
    if (log.endpoint === "chat/completions" && (delivery.chat_text_bytes || delivery.reasoning_bytes)) {
      details += logMeta("已写出 Chat 内容", `正文 ${logNumbers.format(delivery.chat_text_bytes || 0)} 字节 · 思考 ${logNumbers.format(delivery.reasoning_bytes || 0)} 字节`,
        "按 UTF-8 统计内容增量，不含工具参数。断流时可能没有完整内容块可估算用量。");
    }
  }
  if (log.status_code === 499 && edge && Math.abs(total - 900000) <= 3000) {
    details += logMeta("传输时限线索", "连接在约 15 分钟时中断", "时间与 Railway 公网 HTTP 时限接近。请用入口请求 ID 核实，心跳不能延长总时限。");
  }
  return details;
}

function logFirstFrame(log) {
  const d = log.native_diagnostics;
  const frame = d?.first_client_ms || log.first_token_ms;
  return frame ? (d?.ingress?.before_native_ms ?? 0) + frame : 0;
}

function firstFrameLabel(log) {
  if (!log.native_diagnostics?.first_client_ms) return "首次输出";
  const first = log.first_token_ms;
  if (first && first === log.first_reasoning_ms && first !== log.first_text_ms && first !== log.first_tool_ms) return "首帧·思考";
  if (first && first === log.first_text_ms && first !== log.first_tool_ms) return "首帧·正文";
  if (first && first === log.first_tool_ms) return "首帧·工具";
  return "首个内容帧";
}

function toolTimingDetails(log) {
  const d = log.native_diagnostics;
  if (!d) return "";
  const elapsed = t => fmtSeconds((d.ingress?.before_native_ms ?? 0) + t);
  const result = d.tool_result_count ? logMeta("本次请求携带的工具回执",
    `${d.tool_result_count} 条 · ${d.tool_result_errors || 0} 条标记错误`,
    (d.inferred_result_errors ? `其中 ${d.inferred_result_errors} 条由 Claude Code 回执格式识别，转发方未传错误标记。` : "") +
    (d.unavailable_checks ? `${d.unavailable_checks} 条回执报告 Auto Mode 审查不可用，工具未获执行许可。` : "") +
    "工具可能被客户端拒绝，HTTP 状态只反映本次请求。") : "";
  if (!d.tool_start_ms) return result;
  const ready = d.tool_validated_ms;
  if (d.tool_received_ms >= d.tool_start_ms) {
    const received = d.tool_received_ms;
    const check = ready >= received ? (ready === received ? "不足 1 ms" : logNumbers.format(ready - received) + " ms") : "未确认通过";
    return result + logMeta("客户端工具参数", `${logNumbers.format(d.tool_input_bytes || 0)} 字节 · 开始 ${elapsed(d.tool_start_ms)} · 收齐 ${elapsed(received)}`,
      `上游生成与接收 ${logNumbers.format(received - d.tool_start_ms)} ms · 网关校验 ${check} · 执行结果见下一次回执`);
  }
  const duration = ready ? Math.max(0, ready - d.tool_start_ms) : null;
  return result + logMeta("客户端工具参数", `开始 ${elapsed(d.tool_start_ms)} · ${ready ? "校验完成 " + elapsed(ready) : "未记录校验完成"}`,
    duration === null ? "计时起点为网关收到请求头" : `上游生成、接收及校验合计 ${logNumbers.format(duration)} ms，旧记录未分段计时`);
}

const reviewLabels = { Bash: "Bash", Workflow: "Workflow", subagent_hand_back: "子代理结果交接" };

// Older logs lack a subject label. Only inspect their saved input on the
// detail page. A tool mentioned in prior history is not the current action.
function reviewSubject(log) {
  if (log.native_diagnostics?.request_kind !== "permission_check") return "";
  const tag = log.native_diagnostics.review_subject;
  if (Object.hasOwn(reviewLabels, tag)) return reviewLabels[tag];
  try {
    const request = typeof log.request === "string" ? JSON.parse(log.request) : log.request;
    const user = request?.messages?.at(-1);
    if (user?.role !== "user") return "";
    const content = user.content;
    const text = Array.isArray(content) ? content.findLast(part => part?.type === "text" &&
      typeof part.text === "string" && part.text.startsWith("<transcript>"))?.text : content;
    if (typeof text !== "string" || !text.startsWith("<transcript>")) return "";
    const end = text.lastIndexOf("</transcript>");
    if (end < 0) return "";
    const history = text.slice(0, end).trimEnd();
    const line = history.slice(history.lastIndexOf("\n") + 1);
    if (line.length > 64 * 1024) return "";
    const item = JSON.parse(line);
    if (!item || typeof item !== "object" || Object.keys(item).length !== 1) return "";
    if (typeof item.Bash === "string") return reviewLabels.Bash;
    if (typeof item.Workflow === "string") return reviewLabels.Workflow;
    if (typeof item.user === "string" && item.user.includes("<subagent_hand_back>") &&
        item.user.endsWith("</subagent_hand_back>")) return reviewLabels.subagent_hand_back;
  } catch {
    // Older log formats may not preserve a structured review target.
  }
  return "";
}

function effortSource(d) {
  if (d.effort_field === "config.auto_mode_effort") return "系统管理 · 审查思考强度";
  if (d.effort_field === "config.session_title_effort") return "系统管理 · 标题思考强度";
  if (d.review_default_effort) return "审查默认档位";
  return d.effort_field || (d.effort ? "网关解析的请求档位" :
    d.web_generation?.existing ? "沿用的网页生成" : "网页生成参数");
}

function blockedDuplicate(log) {
  return !log.success && !!log.original_request_id && !log.native_diagnostics?.web_generation &&
    logErrorFields(log)?.code === "native_request_already_processed";
}

function logEffort(d) {
  const web = d?.web_generation;
  const level = d?.effort || web?.effort;
  const index = effortLevels.indexOf(level);
  if (level === "auto") {
    return `<span class="log-effort" title="${esc(effortSource(d))} · 由上游决定"><strong>思考 · 自动</strong> <code>auto</code></span>`;
  }
  if (index < 0) {
    const missing = web && !level ? "未指定" : "未记录";
    return `<span class="log-effort muted">思考 · ${missing}</span>`;
  }
  const source = effortSource(d);
  const bars = effortLevels.map((_, i) => `<i${i <= index ? ' class="filled"' : ""}></i>`).join("");
  const note = web?.effort && web.effort !== d.effort
    ? ` · ${web.existing ? "沿用" : "网页"}${d.effort ? " " + esc(web.effort) : ""}`
    : d.review_default_effort ? " · 默认" : "";
  return `<span class="log-effort" title="${esc(source)}">
    <span class="effort-bars" aria-hidden="true">${bars}</span>
    <strong>思考 · ${effortNames[index]}</strong> <code>${level}</code>${note}</span>`;
}

const workspaceLabels = {
  confirmed: "网页已回显关闭设置",
  code_only: "仅确认网页代码执行设置已关闭",
  requested: "已请求关闭，未收到完整回显",
  mismatch: "上游仍显示部分功能开启",
  unsupported: "上游拒绝会话设置",
};

function logNativeDetails(log) {
  const d = log.native_diagnostics;
  if (!d) return "";
  const subject = reviewSubject(log);
  const web = d.web_generation;
  const usage = d.reported_usage;
  const taskKind = d.recovery_task_kind === "notification_marker" ? "由后台完成通知触发" : "由当前请求触发";
  const counters = usage ? [
    ["input_tokens", "输入"], ["output_tokens", "输出"],
    ["cache_read_input_tokens", "缓存读取"], ["cache_creation_input_tokens", "缓存写入"],
  ].filter(([key]) => usage[key] != null).map(([key, label]) => `${label} ${logNumbers.format(usage[key])}`) : [];
  return `
    ${logRequestKinds[d.request_kind] ? logMeta("请求用途", logRequestKinds[d.request_kind], d.request_kind === "claude_code_web_search" ? "仅声明了服务端网页搜索工具" : "按客户端指令特征识别") : ""}
    ${subject ? logMeta("审查对象", subject, subject === reviewLabels.subagent_hand_back
      ? "交接审查与子代理提交结果单独计数。请核对接收方是否收到结果。"
      : "本记录为独立审查请求，动作是否执行以客户端回执为准。") : ""}
    ${web ? logMeta(web.existing ? "沿用的网页模型" : "已发送的网页模型", web.model) : ""}
    ${web?.workspace ? logMeta("客户端工作区保护", workspaceLabels[web.workspace] || "未确认", "仅限本会话。网页设置回显不能保证上游不会选择沙箱工具，网关仍核验工具归属。") : ""}
    ${web?.existing ? logMeta("网页请求", `沿用已有生成 · ${web.tool_count || 0} 个工具`, "本次没有重新发送生成提示词或工具定义") : web?.prompt_bytes != null ? logMeta("网页提示词", `${logNumbers.format(web.prompt_bytes)} 字节 · ${web.tool_count || 0} 个工具`, `最近一次已打开的生成 · 前置指令 ${logNumbers.format(web.prefix_bytes || 0)} 字节（含调用方系统指令） · 工具定义、图片和回执另计`) : ""}
    ${d.effort || web?.effort ? logMeta(blockedDuplicate(log) ? "重试请求档位" : "思考强度", d.effort === "auto" ? "自动 (auto)" : d.effort || web.effort, blockedDuplicate(log) ? "重复请求未发给上游，实际档位见原请求" : effortSource(d)) : ""}
    ${d.output_limit ? logMeta("客户端输出上限", `${logNumbers.format(d.output_limit.value)} Token`, `${d.output_limit.field} · 网页端自行控制上限`) : ""}
    ${d.terminal_tool ? logMeta("终止型工具已交付", d.terminal_tool, `${fmtLogDuration(d.terminal_wait_ms)} 回执宽限期 · 客户端结果以本地记录为准`) : ""}
    ${toolTimingDetails(log)}
    ${d.buffered_tool_output ? logMeta("工具参数交付", "完整校验后集中交付", "缓冲期间不发布可执行工具参数 · 不计算生成 TPS") : ""}
    ${log.stop_reason === "tool_use_limit" ? logMeta("工具次数上限", "当前生成已结束", "已保留上游返回的正文，工作流是否完成请核对终止型工具") : ""}
    ${web?.search_preference ? logMeta("网页搜索偏好", `${web.search_preference} · ${web.search_default ? "网关默认" : "客户端指定"}`, "实际模式由网页端逐次选择，见下方 web_search 的 input.mode。") : ""}
    ${d.web_search_limits ? logMeta("网页搜索限制", "网关校验", "按请求核对搜索次数或来源。网页端可能已经发出查询，不能保证访问或计费上限。") : ""}
    ${d.web_tool_calls ? logMeta("网页内部工具", `${d.web_tool_calls} 次${d.web_tool_errors ? ` · ${d.web_tool_errors} 条错误回执` : ""}`, "由上游处理，网页卡片和授权弹窗不会自动同步到客户端") : ""}
    ${log.original_request_id && log.cause_code === "request_cancelled" ? logMeta("重复请求", "原连接中断，交付情况不确定", "本次未重新执行。请核对原请求编号及本地工具结果。") : d.previous_failure ? logMeta("失败状态来源", "沿用原会话失败", "本次未发起新的上游生成") : ""}
    ${d.recovery_blocked_reason ? logMeta("未能续接的原因", logRecoveryReasons[d.recovery_blocked_reason] || d.recovery_blocked_reason, d.previous_failure ? "原失败记录中的原因" : "本次续接诊断") : ""}
    ${d.recovery_bytes ? logMeta("恢复记录正文", `${logNumbers.format(d.recovery_bytes)} 字节`, `${taskKind} · 含图片引用，不含图片数据`) : ""}
    ${d.recovery_accepted_pages ? logMeta("接手账号累计接收", `${logNumbers.format(d.recovery_accepted_pages)} 页`, "含最终未接手的账号。页数不代表实际计费量") : ""}
    ${d.recovery_accepted_text_bytes ? logMeta("已确认接收的内容", `文本 ${logNumbers.format(d.recovery_accepted_text_bytes)} 字节 · 图片 ${logNumbers.format(d.recovery_accepted_images || 0)} 张`, "含页头、图片标签和重复接收的页面。未确认接收的页面不计。") : ""}
    ${d.recovery_images ? logMeta("恢复图片", `${d.recovery_images} 张${d.recovery_decoded_bytes ? ` · 原图 ${logNumbers.format(d.recovery_decoded_bytes)} 字节` : ""}`, d.recovery_deferred_images ? `计划随记录发送 ${d.recovery_images - d.recovery_deferred_images} 张 · ${d.recovery_deferred_images} 张历史原图可按需读取` : `Base64 编码后 ${logNumbers.format(d.recovery_media_bytes)} 字节 · 按图片块传递`) : ""}
    ${d.recovery_bytes ? logMeta("恢复用量说明", "读取的记录会进入模型上下文", "本地整理不调用模型。下方请求估算未单列内部读页费用，不能据此计算订阅扣量。") : ""}
    ${d.recovery_cause ? logMeta("续接触发原因", ({upstream_rate_limited:"上游额度限制",native_account_rate_limited:"原账号暂不可调度",native_output_exhausted:"输出上限耗尽",upstream_client_tool_timeout:"上游工具等待超时",native_recovery_web_tool_blocked:"续接后选中网页工具"})[d.recovery_cause] || d.recovery_cause) : ""}
    ${counters.length ? logMeta("上游报告的计数", counters.slice(0, 2).join(" · "), counters.slice(2).join(" · ") || "当前响应提供的字段") : ""}`;
}

function throttleLabel(kind) {
  switch (kind) {
    case "concurrency": return "上游标明并发受限";
    case "requests_per_minute": return "上游标明每分钟请求数受限";
    case "tokens_per_minute": return "上游标明每分钟 Token 数受限";
    case "acceleration_limit": return "上游标明请求增速受限";
    case "spend_limit": return "上游标明消费上限";
    case "unspecified": return "上游未说明限流类型";
    default: return "";
  }
}

function temporaryLimit(log) {
  return log.native_diagnostics?.timeline?.some(e => e.stage === "quota_observed" && e.throttle_kind);
}

function limitEvidenceView(entry) {
  const ev = entry.limit_evidence;
  if (!ev) return "";
  const rows = [];
  const stream = ["stream_prelude", "stream_error", "usage_limit"].includes(entry.limit_stage);
  if (!stream) {
    const delay = ev.retry_after_sec > 0 ? `${Number(ev.retry_after_sec)} 秒` :
      ev.retry_after_present ? "已返回，未解析到有效等待时间" : "未返回";
    rows.push(`Retry-After · ${delay}`);
  }
  if (typeof ev.should_retry === "boolean") rows.push(`x-should-retry · ${ev.should_retry}`);
  const shapes = { json: "JSON", nested_json: "内嵌 JSON", non_json: "非 JSON 或无法解析", empty: "空响应", large_or_incomplete: "响应较大或不完整" };
  if (ev.body_format) rows.push(`响应格式 · ${shapes[ev.body_format] || "未识别"}`);
  if (ev.message_hint) {
    const hints = { concurrency: "并发", requests_per_minute: "每分钟请求数", tokens_per_minute: "每分钟 Token 数",
      session_limit: "会话窗口", weekly_limit: "周窗口", acceleration_limit: "请求增速", spend_limit: "消费上限", capacity: "服务负载" };
    rows.push(`错误文案线索 · ${hints[ev.message_hint] || "未知"}（仅供核对）`);
  }
  for (const b of [...(ev.buckets || []), ...(ev.prior_usage || [])]) {
    const fields = [b.observed_at ? `缓存用量 ${b.name}` : b.name];
    if (b.status) fields.push(b.status);
    if (b.percent != null) fields.push(`已用 ${Number(Number(b.percent).toFixed(2))}%`);
    if (b.remaining != null) fields.push(`剩余 ${Number(b.remaining)}`);
    if (b.limit != null) fields.push(`上限 ${Number(b.limit)}`);
    if (b.reset) fields.push(`重置 ${fmtTime(b.reset)}`);
    if (b.observed_at) fields.push(`记录于 ${fmtTime(b.observed_at)}`);
    rows.push(fields.join(" · "));
  }
  if (Array.isArray(ev.signals)) rows.push(...ev.signals);
  if (ev.request_fingerprint) rows.push(`上游请求指纹 · ${ev.request_fingerprint}`);
  return rows.length ? `<details class="log-tools"><summary>上游限制详情</summary><pre>${esc(rows.join("\n"))}</pre></details>` : "";
}

function limitDetail(entry) {
  if (!entry.limit_stage && !entry.limit_source) return "";
  const stages = {
    session_initialization: "初始化", account_lookup: "查询账号", image_upload: "上传图片", conversation_creation: "创建会话",
    thinking_settings: "设置思考", conversation_settings: "设置会话工具", completion: "请求生成",
    stream_prelude: "生成前流事件", stream_error: "流式错误", usage_limit: "生成停止",
    tool_result: "提交回执", upstream_http: "上游请求",
  };
  const sources = {
    usage_limit: "用量限制标记", usage_window: "额度窗口已用尽", retry_after: "上游指定等待",
    official_reset: "上游重置时间", fallback: "未提供明确时限，本地退避",
  };
  const parts = [stages[entry.limit_stage], throttleLabel(entry.throttle_kind)];
  if (!entry.cooldown_source || ["usage_limit", "usage_window"].includes(entry.limit_source)) {
    parts.push(sources[entry.limit_source]);
  }
  if (entry.cooldown_source && !parts.includes(sources[entry.cooldown_source])) parts.push(sources[entry.cooldown_source]);
  if (entry.retry_seconds > 0) parts.push(`冷却 ${Number(entry.retry_seconds)} 秒`);
  const load = entry.concurrent;
  if (load) {
    parts.push(`同账号其他占位 ${Number(load.other)}，其中已确认等待工具 ${Number(load.pending)}，正在停止 ${Number(load.stopping)}`);
  }
  return parts.filter(Boolean).map(x => " · " + esc(x)).join("");
}

function logNativeTimeline(log) {
  const timeline = log.native_diagnostics?.timeline;
  if (!timeline?.length) return "";
  return `<section class="log-detail-section" aria-labelledby="log-timeline-title">
    <div class="log-section-head"><div><h3 id="log-timeline-title">工具、异常与续接时间线</h3></div><span>从请求解析完毕开始计时</span></div>
    <ol class="log-timeline">${timeline.map((entry) => `<li>
      <span>${esc(logTimelineStages[entry.stage] || entry.stage)}${entry.attempt ? ` · ${entry.stage === "account_setup_denied" ? "尝试" : "候选"} ${Number(entry.attempt)}` : ""}${entry.page && entry.pages ? ` · 第 ${Number(entry.page)} / ${Number(entry.pages)} 页` : ""}${entry.phase ? ` · ${esc(setupStages[entry.phase] || handoffStageTitles[entry.phase] || entry.phase)}` : ""}${entry.status ? ` · ${["stream_error", "stream_prelude", "usage_limit"].includes(entry.limit_stage) ? "流事件映射" : "HTTP"} ${Number(entry.status)}` : ""}${limitDetail(entry)}${entry.reason ? ` · ${esc(logSetupAccountChecks[entry.reason] || logRecoveryReasons[entry.reason] || entry.reason)}` : ""}${entry.upstream_error ? ` · ${esc(entry.upstream_error)}` : ""}${entry.validation?.length ? ` · ${esc(entry.validation.join(", "))}` : ""}</span>
      <time>${fmtLogDuration(entry.at_ms)}</time>
      ${limitEvidenceView(entry)}
    </li>`).join("")}</ol>
  </section>`;
}

function logsVisible() {
  return currentRole === "admin" && !$("#page-logs").classList.contains("hidden");
}

function canRefreshLogs() {
  return logsAuto.checked && logsVisible() && !document.hidden && !logFilterTimer &&
    logFilters.checkValidity() && !$("#logs-body .log-check:checked") && !$("#confirm-mask").open;
}

function refreshLogsIfIdle() {
  if (canRefreshLogs() && !logsPending && !livePending) loadLogs(true);
}

function scheduleLogs() {
  clearInterval(logTimer);
  if (logsVisible() && logsAuto.checked) logTimer = setInterval(refreshLogsIfIdle, 5000);
}

function watchLogs(active) {
  ++logsRequest;
  ++detailRequestID;
  logsPending = livePending = false;
  clearTimeout(logFilterTimer);
  logFilterTimer = null;
  $("#logs-body").removeAttribute("inert");
  scheduleLogs();
  if (active) applyLogFilters();
}

function applyLogFilters() {
  clearTimeout(logFilterTimer);
  logFilterTimer = null;
  if (!logsVisible() || !logFilters.checkValidity()) return;
  const params = new URLSearchParams();
  for (const [name, value] of new FormData(logFilters)) {
    if (value.trim()) params.set(name, value.trim());
  }
  const next = params.toString();
  if (logQuery !== next) logsPage = 1;
  logQuery = next;
  loadLogs();
}

async function loadLiveLogs(ticket) {
  const panel = $("#logs-live");
  // A running request has no final account, result or status to filter on.
  if (logQuery || logsPage !== 1) {
    panel.classList.add("hidden");
    panel.replaceChildren();
    livePending = false;
    return;
  }
  livePending = true;
  try {
    const { streams = [], total, detailed } = await api("/api/logs/live");
    if (ticket !== logsRequest) return;
    panel.classList.toggle("hidden", streams.length === 0);
    if (!streams.length) {
      panel.replaceChildren();
      return;
    }
    panel.innerHTML = `<div class="logs-live-head"><strong>进行中的流式调用</strong><span>${total > streams.length ? `显示最近 ${streams.length} 条，共 ${total} 条` : `${total} 条`}</span></div>` + streams.map((s) => `
      <article class="logs-live-stream">
        <div class="logs-live-head"><div class="live-model"><b>${esc(s.model || s.endpoint)}</b>${logEffort(s)}</div><span>解析后已运行 ${fmtLogDuration(s.elapsed_ms)}</span></div>
        <div class="logs-live-metrics">
          <code>${esc(s.request_id)}</code>
          ${s.tool_start_ms && !s.handoff ? `<span>${s.tool_validated_ms ? "工具参数已校验" : "等待上游生成完整工具参数"} · 开始于解析后 ${fmtLogDuration(s.tool_start_ms)}</span>` : ""}
          ${s.handoff ? `<span>${s.handoff.stage === "web_tool_resume_opening" ? "原会话" : "候选 " + Number(s.handoff.attempt)} · ${esc(handoffStageTitles[s.handoff.stage] || s.handoff.stage)} · 当前阶段 ${fmtLogDuration(s.handoff_stage_ms)} · 恢复累计 ${fmtLogDuration(s.handoff_ms)}</span>` : ""}
          ${s.thinking_block_ms || s.thinking ? `<span>${s.thinking ? "思考中" : "思考块"} ${fmtLogDuration(s.thinking_block_ms)}</span>` : ""}
          ${s.summary_updates ? `<span>已收到 ${s.summary_updates} 次摘要 · 最近更新于解析后 ${fmtLogDuration(s.last_summary_ms)}</span>` : ""}
        </div>
        ${s.latest_summary ? `<p>${s.handoff && s.handoff.stage !== "web_tool_resume_opening" ? `<small>候选 ${Number(s.handoff.attempt)} 公开摘要 · 待验证</small> ` : ""}${esc(s.latest_summary)}</p>` : ""}
      </article>`).join("") + (detailed ? "" : `<small>开启详细请求日志后可查看网页公开思考摘要。</small>`);
  } catch {
    if (ticket === logsRequest && !panel.classList.contains("hidden")) panel.textContent = "实时进度加载失败";
  } finally {
    if (ticket === logsRequest) livePending = false;
  }
}

async function loadLogs(background = false) {
  const ticket = ++logsRequest;
  logsPending = true;
  const body = $("#logs-body");
  const params = new URLSearchParams(logQuery);
  params.set("limit", logsPageSize);
  params.set("offset", (logsPage - 1) * logsPageSize);
  if (!background) {
    $("#logs-stats").textContent = "正在读取…";
    $("#btn-logs-delete").disabled = true;
    $("#logs-check-all").disabled = true;
    body.setAttribute("inert", "");
  }
  loadLiveLogs(ticket);
  try {
    const data = await api(`/api/logs?${params}`);
    if (ticket !== logsRequest || (background && !canRefreshLogs())) return;
    const logs = data.logs || [];
    const previousTotal = logsTotal;
    logsTotal = data.total || 0;
    if (!logs.length && logsPage > 1) {
      const last = Math.max(1, Math.ceil(logsTotal / logsPageSize));
      if (logsPage > last) {
        logsPage = last;
        return loadLogs();
      }
    }
    $("#logs-stats").textContent = `${logQuery ? "匹配" : "共"} ${logNumbers.format(logsTotal)} 条 · ${fmtTime(new Date()).slice(11)} 更新`;
    if (background && logsTotal === previousTotal && data.revision && data.revision === logsRevision &&
        logs.length === body.querySelectorAll("tr[data-log-id]").length &&
        logs.every((row, index) => String(row.id) === body.rows[index].dataset.logId)) return;
    logsRevision = data.revision;
    if (!logs.length) {
      body.innerHTML = `<tr><td colspan="10" class="empty">${logQuery ? "没有匹配的调用，请调整筛选条件" : "暂无调用日志"}</td></tr>`;
      updateLogSelection();
      renderLogsPager();
      return;
    }
    body.innerHTML = logs
      .map((l) => {
        const output = l.output_tokens + (l.thinking_tokens ?? 0);
        const hasUsage = l.success || l.input_tokens > 0 || output > 0;
        const usageState = logUsageState(l);
        const first = logFirstFrame(l);
        const firstTone = first === 0 ? "muted" : first <= 3000 ? "ok" : first <= 10000 ? "warn" : "err";
        const firstLabel = firstFrameLabel(l);
        const failedResults = Number(l.native_diagnostics?.tool_result_errors) || 0;
        const webErrors = Number(l.native_diagnostics?.web_tool_errors) || 0;
        const gatewayDeclined = l.native_diagnostics?.timeline?.some(item => item.stage === "web_approval_declined");
        const webWarning = gatewayDeclined ? "网关拒绝网页授权" : webErrors ? `网页工具报错 ${webErrors} 次` : "";
        const receiptLabel = l.native_diagnostics?.unavailable_checks ? "审查不可用" : `收到 ${failedResults} 条错误回执`;
        const subject = l.native_diagnostics?.review_subject;
        const kind = l.native_diagnostics?.request_kind === "permission_check" && Object.hasOwn(reviewLabels, subject)
          ? `${reviewLabels[subject]} 审查`
          : logRequestKinds[l.native_diagnostics?.request_kind] || (l.original_request_id && l.native_diagnostics?.previous_failure ? "原失败回退" : "");
        const outcome = logOutcome(l);
        const total = l.native_diagnostics?.ingress?.elapsed_ms ?? l.duration_ms;
        const durationTone = total === 0 ? "muted" : total <= 30000 ? "ok" : total <= 60000 ? "warn" : "err";
        const statusTone = l.success ? "ok" : l.original_request_id ? "warn" : "err";
        const error = logErrorMessage(l);
        return `<tr data-log-id="${l.id}" class="${statusTone === "err" ? "log-failed" : ""}">
        <td><input class="log-check" type="checkbox" value="${l.id}" aria-label="选择日志 ${l.id}"></td>
        <td class="log-time"><time datetime="${esc(l.created_at)}">${esc(fmtTime(l.created_at))}</time></td>
        <td>${l.account ? `<button class="log-copy log-account" data-copy="${esc(l.account)}" title="${esc(l.account)} · 点击复制">${esc(l.account)}</button>` : '<span class="log-secondary">未分配</span>'}</td>
        <td>${l.model ? `<button class="log-copy log-model" data-copy="${esc(l.model)}" title="${esc(l.model)} · 点击复制"><img src="/static/claude.svg" alt="" width="15" height="15"><span>${esc(l.model)}</span></button>` : `<span class="log-secondary" title="${esc(`${l.method || ""} ${l.path || l.endpoint || ""}`.trim())}">${l.source === "mirror" ? "镜像请求" : "未调用模型"}</span>`}
          ${blockedDuplicate(l) ? '<span class="log-effort muted">未再次生成</span>' : logEffort(l.native_diagnostics)}</td>
        <td class="log-mode"><span class="log-source">${l.source === "mirror" ? "镜像网页" : "兼容 API"}</span><span class="${l.stream ? "is-stream" : ""}">${logIngressFailure(l) ? "未解析" : l.stream ? "流式" : "非流式"}</span>${kind ? `<span class="log-request-kind">${esc(kind)}</span>` : ""}</td>
        <td class="log-tps">${logBufferedOutput(l) ? "缓冲" : l.tps > 0 ? l.tps.toFixed(1) : "—"}</td>
        <td class="log-status-col"><span class="log-status ${statusTone}">${outcome}${l.status_code ? ` · ${l.status_code}` : ""}</span>${failedResults ? `<small class="log-receipt-warning">${receiptLabel}</small>` : ""}${webWarning ? `<small class="log-receipt-warning">${esc(webWarning)}</small>` : ""}</td>
        <td class="log-token">${usageState ? `<span class="log-secondary">${usageState}</span>` : hasUsage ? `<b>${logNumbers.format(l.input_tokens)}</b><i>/</i><b>${logNumbers.format(output)}</b>` : '<span class="log-secondary">—</span>'}</td>
        <td class="log-performance"><span class="log-latency ${firstTone}"><small>${firstLabel}</small><b>${fmtSeconds(first)}</b></span><span class="log-latency ${durationTone}"><small>总计</small><b>${fmtSeconds(total)}</b></span></td>
        <td class="log-details"><button class="log-open act-log-detail" data-id="${l.id}" aria-label="查看调用 ${l.id} 详情" title="${esc(error)}">${error ? `<span class="log-error-preview">${esc(error)}</span>` : "查看详情"}</button></td>
      </tr>`;
      })
      .join("");
    updateLogSelection();
    renderLogsPager();
  } catch (e) {
    if (ticket !== logsRequest || (background && !canRefreshLogs())) return;
    if (background) {
      $("#logs-stats").textContent = "自动刷新失败，保留上次结果，稍后重试";
      return;
    }
    logsRevision = undefined;
    $("#logs-pager").replaceChildren();
    $("#logs-stats").textContent = "";
    body.innerHTML = `<tr><td colspan="10" class="empty">加载失败：${esc(e.message)}</td></tr>`;
    updateLogSelection();
  } finally {
    if (ticket === logsRequest) {
      logsPending = false;
      body.removeAttribute("inert");
    }
  }
}

function updateLogSelection() {
  const checks = [...document.querySelectorAll(".log-check")];
  const selected = checks.filter((el) => el.checked);
  $("#logs-check-all").disabled = !checks.length;
  $("#logs-paused").classList.toggle("hidden", !logsAuto.checked || !selected.length);
  $("#logs-check-all").checked = checks.length > 0 && selected.length === checks.length;
  $("#logs-check-all").indeterminate = selected.length > 0 && selected.length < checks.length;
  $("#btn-logs-delete").disabled = selected.length === 0;
  $("#btn-logs-delete").textContent = selected.length ? `删除选中（${selected.length}）` : "删除选中";
}

async function deleteSelectedLogs() {
  const ids = [...document.querySelectorAll(".log-check:checked")].map((el) => Number(el.value));
  if (!ids.length || !(await confirmDialog(`确认删除选中的 ${ids.length} 条日志？`, { title: "删除日志" }))) return;
  try {
    const data = await api("/api/logs/delete", "POST", { ids });
    logsPage = 1;
    await loadLogs();
    showMsg(`已删除 ${data.removed} 条日志`, "ok");
  } catch (e) {
    showMsg("删除日志失败：" + e.message, "err");
  }
}

async function trimLogs() {
  const input = $("#logs-keep");
  if (!input.reportValidity()) return;
  const keep = input.valueAsNumber;
  if (!Number.isSafeInteger(keep) || keep < 0) return showMsg("请输入有效的保留条数", "err");
  const scope = keep ? `只保留最近 ${keep} 条，删除其余全部记录` : "删除所有调用日志";
  if (!(await confirmDialog(`确定${scope}吗？此操作影响全部日志，不受当前筛选条件限制，且不可撤销。`, { title: "清理日志" }))) return;
  try {
    const data = await api("/api/logs/delete", "POST", { keep });
    logsPage = 1;
    await loadLogs();
    showMsg(`已清理 ${data.removed} 条日志`, "ok");
  } catch (e) {
    showMsg("清理日志失败：" + e.message, "err");
  }
}

async function showLogDetail(id) {
  const ticket = ++detailRequestID;
  try {
    const data = await api(`/api/logs/${encodeURIComponent(id)}`);
    if (ticket !== detailRequestID) return;
    const l = data.log;
    const d = l.native_diagnostics;
    const denied = logSetupDenial(l);
    const usageState = logUsageState(l);
    const partial = usageState === "流未完成";
    const inputLabel = usageState && !l.input_tokens ? usageState : `${logNumbers.format(l.input_tokens || 0)} 估算 Token`;
    const outputLabel = partial ? "无完整输出计数" : usageState || `${logNumbers.format(l.output_tokens || 0)} 估算 Token`;
    const result = l.transport_status_code ? `调用 ${l.status_code} · HTTP ${l.transport_status_code}` : `HTTP ${l.status_code || "—"}`;
    const speed = logBufferedOutput(l) ? "缓冲交付" : l.tps > 0 ? `${l.tps.toFixed(1)} 估算 TPS` : l.success && l.stream && l.first_token_ms && l.duration_ms - l.first_token_ms < 1000 ? "首帧后不足 1 秒，未估算速率" : "";
    $("#log-detail-title").innerHTML = `调用详情 <span>#${l.id}</span>`;
    $("#log-detail-body").innerHTML = `
      <div class="log-detail-meta">
        <div class="log-meta-item"><small>请求</small><b>${esc(l.endpoint)}</b><span class="model-icon-label">${esc(l.model || "—")}</span></div>
        ${logMeta("账号", l.account || "—")}
        ${logMeta("请求 ID", l.request_id || "—")}
        ${l.original_request_id ? logMeta("原请求 ID", l.original_request_id) : ""}
		${l.native_session_id ? logMeta("工具会话 ID", l.native_session_id) : ""}
		${l.stop_reason ? logMeta("本轮结束原因", l.stop_reason) : ""}
		${l.continuation_mode ? logMeta("续接方式", logContinuationModes[l.continuation_mode] || l.continuation_mode, l.continuation_mode) : ""}
		${l.quota_phase ? logMeta(temporaryLimit(l) ? "上游限流阶段" : "限额处理阶段", l.quota_phase) : ""}
		${l.continuation_phase ? logMeta("续接触发阶段", l.continuation_phase) : ""}
		${l.quota_source_account ? logMeta("续接来源账号", l.quota_source_account) : ""}
		${l.quota_source_conversation_id ? logMeta("续接来源网页会话", l.quota_source_conversation_id) : ""}
		${l.conversation_id ? `<div class="log-meta-item"><small>网页会话</small><a href="/api/logs/${encodeURIComponent(l.id)}/conversation" target="_blank" rel="noopener noreferrer">只读查看会话与工具详情</a><a href="/pool/api/select?email=${encodeURIComponent(l.account || "")}&amp;conversation=${encodeURIComponent(l.conversation_id)}" target="_blank" rel="noopener noreferrer">进入完整镜像聊天</a><span>${esc(l.conversation_id)}</span></div>` : ""}
		${logMeta("请求路径", `${l.method || ""} ${l.path || (l.endpoint ? "/v1/" + l.endpoint : "—")}`.trim(), l.source === "mirror" ? "镜像网页" : "兼容 API")}
        ${logMeta("结果", `${logOutcome(l)} · ${result}`, fmtTime(l.created_at))}
        ${denied ? logMeta("上游权限拒绝", denied, d?.request_kind === "permission_check"
          ? "权限审查请求未进入生成阶段。审查服务没有返回决定，不能据此判断动作是否安全。"
          : "该准备步骤未通过，未启动对应的模型生成。请核实上游授权，网关不会降低思考档位。") : ""}
        ${l.cause_code ? logMeta("底层原因", l.cause_code, l.cause_status ? `HTTP ${l.cause_status}` : "") : ""}
        ${skippedSourceGeneration(l) ? logMeta("原账号调度", "已在限额期，跳过生成", "网关依据已有记录判断，本轮未向原账号提交生成请求。")
          : l.upstream_quota_observed === true || (l.upstream_quota_observed === false && l.continuation_status === "paused")
            ? logMeta("原会话本轮限制信号", temporaryLimit(l) ? "上游限流，未确认额度耗尽" : l.upstream_quota_observed ? "已观察到" : "未观察到") : ""}
        ${l.handoff_attempts ? logMeta("恢复尝试总耗时", fmtLogDuration(l.handoff_ms), `${l.handoff_attempts} 次候选尝试，含等待输出`) : ""}
        ${logIngressDetails(l)}
        ${streamDeliveryDetails(l)}
        ${!d?.ingress ? logMeta("总耗时", fmtSeconds(l.duration_ms), speed) : d.ingress.before_native_ms != null ? logMeta("解析后处理耗时", fmtSeconds(l.duration_ms), speed) : ""}
        ${d?.first_event_ms ? logMeta("首个上游事件", fmtSeconds(d.first_event_ms), "从请求解析完毕开始计时") : ""}
        ${logFirstFrame(l) ? logMeta(d?.first_client_ms ? "首个客户端内容帧" : "首个网关输出", fmtSeconds(logFirstFrame(l)), d?.ingress ? `${firstFrameLabel(l)} · 含请求体读取和解析，客户端收到时间可能更晚` : "") : ""}
        ${(l.first_upstream_ms || l.first_reasoning_ms || l.first_text_ms || l.first_tool_ms) ? logMeta("解析后流式内容", `思考 ${fmtSeconds(l.first_reasoning_ms)} · 正文 ${fmtSeconds(l.first_text_ms)}`, `工具 ${fmtSeconds(l.first_tool_ms)}`) : ""}
        ${l.thinking_block_ms ? logMeta("思考块耗时", fmtLogDuration(l.thinking_block_ms), "网关观测") : ""}
        ${l.summary_updates ? logMeta("网页公开思考摘要", `${l.summary_updates} 次更新`, `解析后首段 ${fmtSeconds(l.first_summary_ms)} · 末段 ${fmtSeconds(l.last_summary_ms)}`) : ""}
        ${usageState ? logMeta("日志用量", usageState, partial ? "已记录流式输出。未完成内容可能缺失，不能将缺少计数视为零输出。" : "没有可归属于本次请求的完整模型用量。") : logMeta("可见思考", l.thinking_tokens == null ? "未记录" : `${l.thinking_tokens} 估算 Token`) +
          logMeta("日志用量来源", "网关估算", "列表输出含可见思考，模型输出区单列正文和工具")}
        ${logNativeDetails(l)}
      </div>
      ${logNativeTimeline(l)}
      ${l.error ? `<div class="log-error-box"><b>请求错误</b><span>${esc(l.error)}</span></div>` : ""}
      <section class="log-detail-section"><div class="log-section-head"><div><small>REQUEST</small><h3>请求消息</h3></div><span>${inputLabel}</span></div>${renderLogRequest(l.request)}</section>
      <section class="log-detail-section"><div class="log-section-head"><div><small>RESPONSE</small><h3>模型输出</h3></div><span>${outputLabel}</span></div>${renderLogResponse(l)}</section>`;
    switchPage("log-detail");
    window.scrollTo(0, 0);
  } catch (e) {
    if (ticket === detailRequestID) showMsg("加载日志详情失败: " + e.message, "err");
  }
}

function logOutcome(log) {
  const denied = logSetupDenial(log);
  if (denied) return `${denied}被上游拒绝`;
  switch (logIngressFailure(log)) {
    case "request_body_incomplete": return "请求体传输中断";
    case "request_body_timeout": return "请求体读取超时";
    case "request_cancelled": return "转发前取消";
    case "request_body_too_large": return "请求体过大";
    case "request_body_read_error": return "请求体读取失败";
    case "invalid_request_json": return "请求格式错误";
  }
  if (log.success && log.native_diagnostics?.timeline?.some(entry => entry.stage === "pending_tool_response_transferred")) {
    return "工具响应已转交";
  }
  if (!log.success && log.original_request_id && log.cause_code === "request_cancelled" && logErrorFields(log)?.code === "native_request_already_processed") return "原请求断开后重复提交";
  if (!log.success && log.native_diagnostics?.previous_failure) {
    if (log.continuation_phase === "after_tool_timeout") return "沿用工具超时暂停";
    if (log.quota_phase) return "沿用额度暂停";
    if (log.continuation_status === "paused") return "沿用续接暂停";
    return "沿用原请求失败";
  }
  if (log.original_request_id) {
    if (log.success) return log.native_diagnostics?.timeline?.some(entry => entry.stage === "pending_tool_response_delivered") ? "回退已交付工具" : "已补发原响应";
    return logErrorFields(log)?.code === "native_idempotency_conflict" ? "幂等键冲突" : "重复提交已拦截";
  }
  if (log.continuation_status === "paused") {
    if (log.error?.startsWith("native_stop_unconfirmed:") || logErrorFields(log)?.code === "native_stop_unconfirmed") return "网页结束状态未确认";
    if (log.cause_code === "native_recovery_web_tool_blocked") return "网页工具续接暂停";
    if (log.continuation_phase === "after_output_limit") return "输出上限续接暂停";
    if (log.continuation_phase === "after_tool_timeout") return "工具超时续接暂停";
    if (log.continuation_phase) return "接手后暂停";
    if (log.quota_phase) return temporaryLimit(log) ? "限流后暂停" : log.upstream_quota_observed === true ? "额度暂停" : "续接暂停";
    return "工具回执暂停";
  }
  if (log.stop_reason === "tool_use_limit" || log.error?.startsWith("native_tool_use_limit:") || logErrorFields(log)?.code === "native_tool_use_limit") return "达到上游工具次数上限";
  if (!log.success && log.status_code === 429) {
    if (temporaryLimit(log)) return "上游限流";
    if (log.error?.startsWith("native_accounts_busy:") || log.error?.startsWith("native_account_capacity:") || log.error?.startsWith("native_capacity:")) return "网关并发已满";
    if (log.error?.startsWith("native_accounts_cooling_down:")) return "网关冷却中";
    return log.upstream_quota_observed ? "上游限制" : "请求受限";
  }
  if (!log.success) return log.status_code === 499 ? "连接已取消" : "失败";
  if (log.stop_reason === "model_context_window_exceeded") return "达到模型上下文上限";
  if (log.stop_reason === "max_tokens") return log.output_tokens > 0 ? "输出达到上限" : "输出上限耗尽 · 无内容";
  if (log.native_diagnostics?.request_kind === "permission_check" && log.stop_reason === "end_turn") return "审查请求已返回";
  if (log.continuation_status === "resumed") {
    const local = log.continuation_mode === "same_conversation";
    if (log.stop_reason === "tool_use" && (log.continuation_phase === "after_tool_timeout" || log.native_diagnostics?.recovery_cause === "upstream_client_tool_timeout")) return "工具超时后续接成功";
    if (log.stop_reason === "tool_use") return local ? "原会话续接后返回工具调用" : "换号后返回工具调用";
    return local ? "原会话续接" : "换号续接";
  }
  if (log.native_diagnostics?.terminal_tool) return "已交付终止型工具";
  return log.stop_reason === "tool_use" ? "返回工具调用" : "成功";
}

function logErrorFields(log) {
  if (log.error?.startsWith("{")) {
    try { return JSON.parse(log.error); } catch { return null; }
  }
  return null;
}

function logErrorMessage(log) {
  return logErrorFields(log)?.message || log.error || "";
}

function logMeta(label, value, sub = "") {
  return `<div class="log-meta-item"><small>${esc(label)}</small><b>${esc(value)}</b>${sub ? `<span>${esc(sub)}</span>` : ""}</div>`;
}

function detailDisabled() {
  return `<div class="log-detail-off"><b>未记录详细内容</b><span>可在系统管理中开启“记录详细请求日志”。</span></div>`;
}

function renderLogRequest(value) {
  if (!value) return detailDisabled();
  if (typeof value === "string") {
    try { value = JSON.parse(value); } catch { return `<pre class="log-detail-text">${esc(value)}</pre>`; }
  }
  const rows = [];
  if (value.system) rows.push({ role: "system", content: value.system });
  if (value.instructions) rows.push({ role: "system", content: value.instructions });
  const input = value.messages ?? value.input;
  if (Array.isArray(input)) rows.push(...input);
  else if (input != null) rows.push({ role: "user", content: input });
  const messages = rows.map(renderLogMessage).join("");
  const nav = rows.length > 1 ? `<nav class="log-message-nav"><small>消息目录 · ${rows.length}</small>${rows.map((row, i) => `<button class="log-nav-item${i ? "" : " active"}" data-target="log-message-${i}"><b>${String(i + 1).padStart(2, "0")}</b><span>${esc(logRole(row))}</span><em>${esc(logPreview(row))}</em></button>`).join("")}</nav>` : "";
  const tools = Array.isArray(value.tools) && value.tools.length
    ? `<details class="log-tools"><summary>${value.tools.length} 个工具定义</summary><pre>${esc(JSON.stringify(value.tools, null, 2))}</pre></details>` : "";
  return messages || tools ? `<div class="${nav ? "log-request-layout" : ""}">${nav}<div class="log-messages">${messages}</div></div>${tools}` : `<pre class="log-detail-text">${esc(JSON.stringify(value, null, 2))}</pre>`;
}

function renderLogResponse(log) {
  const value = log.response;
  if (!value) return detailDisabled();
  try {
    const blocks = JSON.parse(value);
    if (blocks == null) return `<div class="log-response">${logUsageState(log) === "流未完成" ? "流已中断，没有保存完整输出块。" : "未记录模型内容。请结合请求状态查看。"}</div>`;
    if (Array.isArray(blocks) && blocks.every((b) => b && typeof b.type === "string")) {
      const text = blocks.filter((b) => b.type === "text").map((b) => b.text || "").join("\n\n");
      const calls = blocks.filter((b) => ["tool_use", "server_tool_use", "mcp_tool_use"].includes(b.type));
      const deliveryTitles = { returned: "已返回客户端", transferred: "交由非流式回退交付", blocked: "网关已拦截", observed: "上游提出，交付未确认", web_internal: "网页内部工具" };
      const failed = new Set(blocks.filter((b) => b.tool_use_id && (b.is_error || b.content?.error_code)).map((b) => b.tool_use_id));
      const callViews = calls.map((b) => {
        const fallback = log.success && log.stop_reason === "tool_use" ? "returned" : "observed";
        const delivery = Object.hasOwn(deliveryTitles, b.gateway_tool_delivery) ? b.gateway_tool_delivery : fallback;
        const title = b.type === "tool_use" || delivery === "blocked" || delivery === "web_internal" ? deliveryTitles[delivery] : "服务端工具调用";
        const mode = b.type === "server_tool_use" && ["standard", "extended"].includes(b.input?.mode) ? ` · ${b.input.mode}` : "";
        return `<details class="log-tools" open><summary>${title} · ${esc(b.name || "未命名工具")}${mode}${failed.has(b.id) ? " · 工具返回错误" : ""}</summary><pre>${esc(JSON.stringify({ id: b.id, input: b.input ?? {} }, null, 2))}</pre></details>`;
      }).join("");
      const omitted = blocks.find((b) => b.type === "native_tool_compatibility")?.omitted_tools;
      const compatibility = Array.isArray(omitted) && omitted.length
        ? `<div class="log-detail-off"><b>本轮省略的工具</b><span>${esc(omitted.join("、"))}</span></div>` : "";
      const empty = calls.length ? "本轮无正文，工具状态见下方。" : blocks.length ? "上游仅返回思考或内部内容。" : "本轮未产生模型内容。";
      return `${compatibility}<div class="log-response">${text ? renderMarkdown(text) : esc(empty)}</div>${callViews}<details class="log-tools"><summary>上游内容块（诊断记录，非客户端响应原文）</summary><pre>${esc(JSON.stringify(blocks, null, 2))}</pre></details>`;
    }
  } catch { /* Legacy responses are plain Markdown. */ }
  return `<div class="log-response">${renderMarkdown(value)}</div>`;
}

function logRole(message) {
  const role = message.role || message.type || "input";
  return { system: "SYSTEM", user: "USER", assistant: "ASSISTANT", tool: "TOOL", function_call: "FUNCTION", function_call_output: "RESULT" }[role] || role.toUpperCase();
}

function logPreview(message) {
  const content = message.content ?? message.output ?? message.arguments ?? message.name ?? "";
  const text = typeof content === "string" ? content : Array.isArray(content) ? content.map((part) => part.text || part.content || part.name || part.type || "").join(" ") : JSON.stringify(content);
  return text.replace(/\s+/g, " ").trim().slice(0, 28) || "—";
}

function renderLogMessage(message, index) {
  const role = message.role || message.type || "input";
  const content = message.content ?? message.output ?? message.arguments ?? message;
  return `<article id="log-message-${index}" class="log-message role-${esc(role)}"><header><span>${esc(logRole(message))}</span>${message.name ? `<b>${esc(message.name)}</b>` : ""}${message.call_id || message.tool_call_id ? `<code>${esc(message.call_id || message.tool_call_id)}</code>` : ""}</header><div>${renderLogContent(content)}</div></article>`;
}

function renderLogContent(content) {
  if (typeof content === "string") return `<div class="log-message-text">${renderMarkdown(content)}</div>`;
  if (!Array.isArray(content)) return `<pre>${esc(JSON.stringify(content, null, 2))}</pre>`;
  return content.map((part) => {
    if (part.type === "text" || part.type === "input_text" || part.type === "output_text") return `<div class="log-message-text">${renderMarkdown(part.text || "")}</div>`;
    const url = part.image_url?.url || part.image_url || (part.type === "image" && part.source?.data ? `data:${part.source.media_type};base64,${part.source.data}` : "");
    if (url && /^data:image\//.test(url) && !url.includes("[媒体内容未保存")) return `<figure class="log-image"><img src="${esc(url)}" alt="请求图片"><figcaption>${esc(part.type)}</figcaption></figure>`;
    return `<div class="log-block"><span>${esc(part.type || "block")}</span><pre>${esc(JSON.stringify(part, null, 2))}</pre></div>`;
  }).join("");
}

function renderLogsPager() {
  renderPager($("#logs-pager"), logsTotal, logsPage, logsPageSize);
}

async function logout() {
  try {
    const { response, data } = await requestJSON("/api/logout", { method: "POST" });
    if (!response.ok) throw new Error(errorMessage(data, response.status));
    clearAuth();
    window.location.href = "/";
  } catch (e) { showMsg("退出登录失败：" + e.message, "err"); }
}

$("#nav").addEventListener("click", (e) => {
  const item = e.target.closest(".nav-item");
  if (item) switchPage(item.dataset.page);
});

$("#model-list-panel").addEventListener("toggle", e => {
  if (e.target.open && currentRole === "admin" && !$("#page-accounts").classList.contains("hidden")) loadAccountModels();
});
$("#account-models").addEventListener("click", (e) => {
  const btn = e.target.closest(".model-pill");
  if (!btn) return;
  const model = btn.dataset.model;
  navigator.clipboard?.writeText(model).then(
    () => showMsg(`已复制模型：${model}`, "ok"),
    () => showMsg("复制失败，请手动选择", "err"),
  );
});

$("#btn-refresh").addEventListener("click", refreshAccountsPage);
$("#btn-refresh-all").addEventListener("click", refreshAllAccounts);
$("#btn-import").addEventListener("click", () => {
  $("#import-progress").classList.add("hidden");
  $("#import-mask").classList.remove("hidden");
  $("#import-keys").focus();
});
$("#btn-import-submit").addEventListener("click", importAccounts);
for (const id of ["#btn-import-cancel", "#import-close"]) {
  $(id).addEventListener("click", () =>
    $("#import-mask").classList.add("hidden"),
  );
}
$("#import-mask").addEventListener("click", (e) => {
  if (e.target === $("#import-mask")) $("#import-mask").classList.add("hidden");
});
$("#btn-del-expired").addEventListener("click", () => changeAccounts("delete_expired", ACCOUNTS));
$("#account-export").addEventListener("click", exportAccounts);
for (const action of ["disable", "restore", "delete"]) {
  $("#account-" + action).addEventListener("click", () => changeAccounts(action));
}
$("#account-check-all").addEventListener("change", e => {
  for (const check of $("#acc-body").querySelectorAll(".account-check")) {
    const id = Number(check.value);
    if (e.target.checked) selectedAccounts.add(id);
    else selectedAccounts.delete(id);
  }
  updateAccountSelection();
});
$("#acc-body").addEventListener("change", e => {
  if (!e.target.matches(".account-check")) return;
  const id = Number(e.target.value);
  if (e.target.checked) selectedAccounts.add(id);
  else selectedAccounts.delete(id);
  updateAccountSelection();
});
$("#account-select-filtered").addEventListener("click", () => {
  for (const a of filteredAccounts()) selectedAccounts.add(a.id);
  updateAccountSelection();
});
$("#account-clear").addEventListener("click", () => {
  selectedAccounts.clear();
  updateAccountSelection();
});
for (const event of ["input", "change"]) {
  $("#page-system").addEventListener(event, () => {
    if (configState === "ready") showConfigState();
  });
}
$("#btn-cfg-save").addEventListener("click", saveConfig);
$("#btn-connection-check").addEventListener("click", checkConnection);
$("#btn-logout").addEventListener("click", logout);
$("#btn-key-create").addEventListener("click", createKey);
$("#btn-test-send").addEventListener("click", sendTestChat);
$("#btn-test-stop").addEventListener("click", () => chatController?.abort());
$("#test-model").addEventListener("change", e => {
  if (e.target.value) savePreference("chat.model", e.target.value);
});
$("#btn-chat-clear").addEventListener("click", () => {
  chatController?.abort();
  chatController = undefined;
  showChatBusy(false);
  $("#test-hint").textContent = "";
  chatHistory = [];
  chatSession = undefined;
  chatImages = [];
  loadingImages = 0;
  $("#test-message").value = "";
  $("#chat-attachments").innerHTML = "";
  $("#chat-messages").innerHTML = '<div class="chat-empty">开始一段新的对话吧</div>';
  $("#test-message").focus();
});
$("#chat-image").addEventListener("change", (e) => {
  readChatImages(e.target.files);
  e.target.value = "";
});
$("#chat-attachments").addEventListener("click", (e) => {
  const btn = e.target.closest("button[data-index]");
  if (!btn) return;
  chatImages.splice(Number(btn.dataset.index), 1);
  renderChatImages();
});
$("#test-message").addEventListener("keydown", (e) => {
  if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
    e.preventDefault();
    sendTestChat();
  }
});
$("#test-message").addEventListener("paste", (e) => {
  const files = Array.from(e.clipboardData?.items || [])
    .filter((item) => item.kind === "file" && item.type.startsWith("image/"))
    .map((item) => item.getAsFile())
    .filter(Boolean);
  if (!files.length) return;
  e.preventDefault();
  readChatImages(files);
});
$("#btn-logs-refresh").addEventListener("click", () => {
  if (logFilters.reportValidity()) applyLogFilters();
});
logsAuto.addEventListener("change", () => {
  try { localStorage.setItem(logsAutoKey, logsAuto.checked ? "1" : "0"); }
  catch { showMsg("浏览器无法保存偏好，本次设置仍然有效", "err"); }
  scheduleLogs();
  updateLogSelection();
});
document.addEventListener("visibilitychange", refreshLogsIfIdle);
logFilters.addEventListener("submit", e => {
  e.preventDefault();
  applyLogFilters();
});
logFilters.addEventListener("reset", () => {
  // Wait until the browser has restored the form controls to their defaults.
  clearTimeout(logFilterTimer);
  logFilterTimer = setTimeout(applyLogFilters, 0);
});
logFilters.addEventListener("input", e => {
  clearTimeout(logFilterTimer);
  logFilterTimer = null;
  if (e.isComposing) return;
  if (e.target.type === "checkbox") {
    if (logFilters.reportValidity()) applyLogFilters();
    return;
  }
  logFilterTimer = setTimeout(applyLogFilters, 300);
});
$("#log-lookup").addEventListener("submit", e => {
  e.preventDefault();
  const key = $("#log-lookup-id").value.trim().replace(/^#/, "").toLowerCase();
  if (!/^(?:[1-9]\d*|req_[0-9a-f]{32})$/.test(key)) {
    showMsg("请输入日志编号或完整的 req_ 请求 ID", "err");
    return;
  }
  showLogDetail(key);
});
$("#btn-logs-delete").addEventListener("click", deleteSelectedLogs);
$("#btn-logs-trim").addEventListener("click", trimLogs);
$("#logs-check-all").addEventListener("change", (e) => {
  document.querySelectorAll(".log-check").forEach((el) => (el.checked = e.target.checked));
  updateLogSelection();
});
$("#logs-page-size").addEventListener("change", (e) => {
  logsPageSize = Number(e.target.value) || 10;
  logsPage = 1;
  loadLogs();
});
$("#logs-pager").addEventListener("click", (e) => {
  const btn = e.target.closest(".page-btn");
  if (!btn || btn.disabled) return;
  const p = Number(btn.dataset.page);
  if (p && p !== logsPage) {
    logsPage = p;
    loadLogs();
  }
});
$("#logs-body").addEventListener("click", async (e) => {
  const copy = e.target.closest("[data-copy]");
  if (copy) {
    try {
      await navigator.clipboard.writeText(copy.dataset.copy);
      showMsg("已复制", "ok");
    } catch {
      showMsg("复制失败，请手动选择", "err");
    }
    return;
  }
  if (e.target.classList.contains("log-check")) updateLogSelection();
  const btn = e.target.closest(".act-log-detail");
  const row = e.target.closest("tr[data-log-id]");
  if (btn || (row && !e.target.closest("input"))) showLogDetail(btn?.dataset.id || row.dataset.logId);
});
$("#log-detail-back").addEventListener("click", () => switchPage("logs"));
$("#log-detail-body").addEventListener("click", (e) => {
  const item = e.target.closest(".log-nav-item");
  if (!item) return;
  item.parentElement.querySelector(".active")?.classList.remove("active");
  item.classList.add("active");
  document.getElementById(item.dataset.target).scrollIntoView({ behavior: matchMedia("(prefers-reduced-motion: reduce)").matches ? "auto" : "smooth", block: "start" });
});

$("#keys-body").addEventListener("click", (e) => {
  const tr = e.target.closest("tr[data-id]");
  if (!tr) return;
  if (e.target.classList.contains("act-key-del")) deleteKey(tr.dataset.id);
  else if (e.target.classList.contains("act-copy")) {
    const key = keyValues.get(tr.dataset.id);
    if (!key || !navigator.clipboard) return showMsg("当前环境不支持复制密钥", "err");
    navigator.clipboard?.writeText(key).then(
      () => showMsg("已复制密钥", "ok"),
      () => showMsg("复制失败，请手动选择", "err"),
    );
  }
});

$("#detail-close").addEventListener("click", closeDetail);
$("#detail-mask").addEventListener("click", (e) => {
  if (e.target === $("#detail-mask")) closeDetail();
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && !$("#detail-mask").classList.contains("hidden"))
    closeDetail();
  if (e.key === "Escape") $("#import-mask").classList.add("hidden");
});

$("#status-tabs").addEventListener("click", (e) => {
  const tab = e.target.closest(".tab");
  if (!tab || filterStatus === tab.dataset.status) return;
  filterStatus = tab.dataset.status;
  selectedAccounts.clear();
  curPage = 1;
  renderStats();
  renderTable();
});

$("#search").addEventListener("input", (e) => {
  searchKw = e.target.value;
  selectedAccounts.clear();
  curPage = 1;
  renderTable();
});

$("#page-size").addEventListener("change", (e) => {
  pageSize = Number(e.target.value);
  curPage = 1;
  renderTable();
});

$("#pager").addEventListener("click", (e) => {
  const btn = e.target.closest(".page-btn");
  if (!btn || btn.disabled) return;
  const p = parseInt(btn.dataset.page, 10);
  if (p >= 1) {
    curPage = p;
    renderTable();
  }
});

$("#acc-body").addEventListener("click", (e) => {
  const tr = e.target.closest("tr[data-email]");
  if (!tr) return;
  const email = tr.dataset.email;
  if (e.target.classList.contains("act-refresh"))
    refreshAccount(email, e.target);
  else if (e.target.classList.contains("act-detail")) openDetail(email);
  else if (e.target.classList.contains("act-del")) changeAccounts("delete", ACCOUNTS.filter(a => a.id === Number(tr.dataset.id)));
});

const overview = typeof initOverview === "function" ? initOverview($("#page-overview"), api, showMsg) : {
  load() { $("#overview-status").textContent = "概览组件加载失败，请刷新；其他页面仍可使用。"; },
};
const pool = initPool($("#page-pool"));
if (currentRole !== "admin") {
  adminRoot
    .querySelectorAll('.nav-item:not([data-page="pool"])')
    .forEach((el) => el.classList.add("hidden"));
}
switchPage(initialPage);
}

function initLogin() {
  const loginRoot = document.querySelector(".view-login");
  const form = loginRoot.querySelector("#form");
  const errEl = loginRoot.querySelector("#err");
  const btn = loginRoot.querySelector("#btn");
  const credentialEl = loginRoot.querySelector("#credential");

  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    errEl.textContent = "";
    btn.disabled = true;
    try {
      const { response: res, data } = await requestJSON("/api/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          credential: credentialEl.value,
        }),
      });
      if (res.ok) {
        const { role } = data;
        saveAuth(credentialEl.value, role);
        boot();
        return;
      }
      errEl.textContent = errorMessage(data, res.status);
    } catch (e) {
      errEl.textContent = "网络错误：" + e.message;
    } finally {
      btn.disabled = false;
    }
  });
}

function initPool(poolRoot) {
  const $pool = (sel) => poolRoot.querySelector(sel);
  const listEl = $pool("#pool-list");
  const countEl = $pool("#pool-count");
  const pagerEl = $pool("#pool-pager");

  let accounts = [];
  let current = "";
  let curPage = 1;
  const pageSize = 32;

  const statusLabel = accountLabels;
  const iconArrow =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M5 12h14M13 6l6 6-6 6"/></svg>';

  function poolLimits(account) {
    const limits = activeRateLimits(account);
    if (!limits.length) return "";
    const until = Math.max(...limits.map(limit => Date.parse(limit.until)));
    const label = limits.length > 1 ? "最晚恢复" : "预计恢复";
    return `<div class="meta" title="${esc(rateLimitText(account))}">${label} ${esc(fmtTime(until).slice(5, 16))}</div>`;
  }

  function render() {
    if (!accounts.length) {
      countEl.textContent = "";
      listEl.innerHTML = `<div class="empty">号池暂无可用账号</div>`;
      pagerEl.innerHTML = "";
      return;
    }
    countEl.textContent = `（共 ${accounts.length} 个）`;

    const totalPages = Math.max(1, Math.ceil(accounts.length / pageSize));
    if (curPage > totalPages) curPage = totalPages;
    const start = (curPage - 1) * pageSize;
    const pageRows = accounts.slice(start, start + pageSize);

    listEl.innerHTML = pageRows
      .map((a, i) => {
        const st = statusOf(a);
        const isCur = a.email === current;
        const no = start + i + 1;
        return `<div class="pool-card${isCur ? " current" : ""}" data-email="${esc(a.email)}">
          <div class="pool-card-head">
            <span class="card-logo"><img src="/static/claude.svg" alt="Claude"></span>
            <div class="acc-no">账号 #${no}${isCur ? ` <span class="curtag">当前</span>` : ""}</div>
            <div class="card-state">
              <span class="st ${esc(st)}"><span class="dot"></span>${esc(statusLabel[st] || st)}</span>
            </div>
          </div>
          <div class="pool-card-body">
            <div class="meta">
              <span class="pool-email" title="${esc(a.email)}">${esc(a.email)}</span>
            </div>
            <div class="pool-usage">
              <div><span class="pool-usage-label">5 小时<span>用量</span></span>${renderAccountUsage(a, "5h")}</div>
              <div><span class="pool-usage-label">7 天<span>用量</span></span>${renderAccountUsage(a, "7d")}</div>
            </div>
            ${poolLimits(a)}
          </div>
          <div class="pool-card-foot">
            <span class="account-plan" title="订阅套餐">${esc(accountPlanText(a.subscription_plan))}</span>
            <span class="enter">${st === "limited" ? "查看会话" : "进入使用"} ${iconArrow}</span>
          </div>
        </div>`;
      })
      .join("");

    renderPager(totalPages);
  }

  function renderPager(totalPages) {
    if (totalPages <= 1) {
      pagerEl.innerHTML = "";
      return;
    }
    const btn = (label, page, disabled, active) =>
      `<button class="page-btn${active ? " active" : ""}" data-page="${page}"${disabled ? " disabled" : ""}>${label}</button>`;
    let html = btn("上一页", curPage - 1, curPage === 1, false);
    for (let p = 1; p <= totalPages; p++)
      html += btn(p, p, false, p === curPage);
    html += btn("下一页", curPage + 1, curPage === totalPages, false);
    html += `<span class="pager-info">${curPage}/${totalPages} 页</span>`;
    pagerEl.innerHTML = html;
  }

  let poolKey = authToken;
  const keyMask = document.querySelector("#pool-key-mask");
  const keyInput = document.querySelector("#pool-key-input");
  const keySubmit = document.querySelector("#pool-key-submit");
  const keyErr = document.querySelector("#pool-key-err");

  async function apiFetch(url, opts = {}) {
    const headers = Object.assign({ Accept: "application/json" }, opts.headers);
    if (poolKey) headers.Authorization = "Bearer " + poolKey;
    const { response: res, data } = await requestJSON(
      url,
      Object.assign({ cache: "no-store" }, opts, { headers }),
    );
    if (res.status === 401) {
      clearAuth();
      poolKey = "";
      showKeyPrompt("请输入有效的访问密钥");
      throw new Error("unauthorized");
    }
    if (!res.ok) throw new Error(errorMessage(data, res.status));
    return data;
  }

  function showKeyPrompt(msg) {
    keyErr.textContent = msg || "";
    keyMask.classList.remove("hidden");
    setTimeout(() => keyInput.focus(), 30);
  }

  async function submitKey() {
    const val = keyInput.value.trim();
    if (!val) {
      keyErr.textContent = "请输入密钥";
      return;
    }
    try {
      const { response: res, data } = await requestJSON("/api/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ credential: val }),
      });
      if (res.status === 401) {
        keyErr.textContent = "密钥无效";
        return;
      }
      if (!res.ok) throw new Error(errorMessage(data, res.status));
      const { role } = data;
      poolKey = val;
      saveAuth(val, role);
      if (role === "admin") {
        boot();
        return;
      }
      keyMask.classList.add("hidden");
      load();
    } catch (e) {
      keyErr.textContent = "网络错误：" + e.message;
    }
  }

  async function load() {
    try {
      const data = await apiFetch("/pool/api/list");
      accounts = data.accounts || [];
      current = data.current || "";
      render();
    } catch (e) {
      if (e.message !== "unauthorized") countEl.textContent = "（加载失败）";
    }
  }

  async function selectAccount(email) {
    try {
      await apiFetch("/pool/api/select?email=" + encodeURIComponent(email), {
        redirect: "error",
      });
      window.location.href = "/new";
    } catch (e) {
      if (e.message !== "unauthorized") alert("切换账号失败：" + e.message);
    }
  }

  $pool("#btn-pool-refresh").addEventListener("click", load);
  $pool("#btn-pool-random")
    .addEventListener("click", () => selectAccount(""));
  keySubmit.addEventListener("click", submitKey);
  keyInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter") submitKey();
  });

  listEl.addEventListener("click", (e) => {
    const card = e.target.closest(".pool-card");
    if (!card) return;
    const email = card.dataset.email;
    if (email === current) window.location.href = "/new";
    else selectAccount(email);
  });

  pagerEl.addEventListener("click", (e) => {
    const b = e.target.closest(".page-btn");
    if (!b || b.disabled) return;
    curPage = parseInt(b.dataset.page, 10) || 1;
    render();
  });

  return { load };
}

function resolvePage() {
  if (!authRole || !authToken) return { page: "login", role: "guest" };
  return {
    page: "admin",
    role: authRole,
    initialPage: authRole === "admin" ? "overview" : "pool",
  };
}

function boot() {
  const { page, role, initialPage } = resolvePage();
  document.body.dataset.page = page;
  document.body.dataset.role = role;
  document
    .querySelectorAll(".view")
    .forEach((el) =>
      el.classList.toggle("hidden", !el.classList.contains("view-" + page)),
    );

  if (page === "admin")
    document.title = role === "admin" ? "Claude2API · 数据概览" : "Claude2API · 号池选择";
  else if (page === "login") document.title = "登录 · Claude2API";
  else document.title = "Claude2API · 选择账号";

  if (page === "admin") initAdmin(initialPage, role);
  else if (page === "login") initLogin();
}

async function loadAppVersion() {
  const button = document.querySelector("#app-version");
  const status = document.querySelector("#version-update-status");
  const check = document.querySelector("#version-check-state");
  check.textContent = "检查中…";
  check.classList.remove("is-update");
  try {
    const { response, data: version } = await requestJSON("/api/version");
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    checkDashboardRevision(version.web_revision);
    document.querySelector("#app-version-text").textContent = version.version;
    document.querySelector("#version-update-dot").classList.toggle("hidden", !version.update_available);
    status.classList.toggle("hidden", !version.update_available);
    status.textContent = version.update_available ? `有新版本 ${version.latest_version}` : "";
    document.querySelector("#version-current").textContent = version.version;
    const disabled = version.check_enabled === false;
    document.querySelector("#version-latest").textContent = disabled ? "—" : version.check_failed ? "暂不可用" : version.latest_version;
    check.textContent = disabled ? "未启用更新检查" : version.check_failed ? "检查失败" : version.update_available ? "有更新" : "未发现更新";
    check.classList.toggle("is-update", version.update_available);
    const detail = disabled ? `当前 ${version.version}` : version.check_failed ? `当前 ${version.version}，暂时无法检查更新` : version.update_available ? `当前 ${version.version}，可更新至 ${version.latest_version}` : `当前 ${version.version}，未发现新版本`;
    button.title = `${detail}，点击查看更新记录`;
    button.setAttribute("aria-label", `查看版本更新记录，${detail}`);
  } catch {
    button.title = "版本信息暂时无法读取，点击查看更新记录";
    button.setAttribute("aria-label", button.title);
    document.querySelector("#app-version-text").textContent = "版本未知";
    document.querySelector("#version-update-dot").classList.add("hidden");
    document.querySelector("#version-current").textContent = "读取失败";
    document.querySelector("#version-latest").textContent = "暂不可用";
    check.textContent = "检查失败";
    status.classList.add("hidden");
  }
}

async function openVersionHistory() {
  const dialog = document.querySelector("#version-dialog");
  const history = document.querySelector("#version-history");
  history.textContent = "正在读取更新记录…";
  dialog.showModal();
  loadAppVersion();
  try {
    const response = await fetch("/api/changelog", { cache: "no-store", signal: AbortSignal.timeout(30000) });
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    const markdown = await response.text();
    if (typeof marked === "undefined") {
      history.style.whiteSpace = "pre-wrap";
      history.textContent = markdown;
      return;
    }
    const releases = [];
    let kind;
    for (const token of marked.lexer(markdown)) {
      if (token.type === "heading" && token.depth === 2) {
        const [version, date] = token.text.split(" · ");
        kind = "";
        releases.push({ version, date, changes: [] });
      } else if (token.type === "heading" && token.depth === 3) {
        kind = token.text;
      } else if (token.type === "list" && releases.length) {
        releases.at(-1).changes.push(...token.items.map((item) => ({ kind, text: item.text })));
      }
    }
    history.innerHTML = releases.map((release) => `<section class="release-entry">
      <div class="release-head"><h3>${esc(release.version)}</h3>${release.date ? `<time datetime="${esc(release.date)}">${esc(release.date)}</time>` : ""}</div>
      <ul class="release-changes">${release.changes.map((change) => `<li>${change.kind ? `<span class="change-tag" data-kind="${esc(change.kind)}">${esc(change.kind)}</span>` : ""}<span>${esc(change.text)}</span></li>`).join("")}</ul>
    </section>`).join("");
    history.scrollTop = 0;
  } catch {
    history.textContent = "更新记录暂时无法读取，请关闭后重试，或前往 GitHub 查看。";
  }
}

function checkDashboardRevision(revision) {
  const loaded = document.querySelector('meta[name="web-revision"]')?.content;
  if (revision && loaded && revision !== loaded) document.querySelector("#dashboard-update")?.classList.remove("hidden");
}

document.querySelector("#dashboard-reload")?.addEventListener("click", () => location.reload());
document.querySelector("#app-version").addEventListener("click", openVersionHistory);
document.querySelector("#version-close").addEventListener("click", () => document.querySelector("#version-dialog").close());
document.querySelector("#version-dialog").addEventListener("click", (event) => {
  if (event.target !== event.currentTarget) return;
  const bounds = event.currentTarget.getBoundingClientRect();
  if (event.clientX < bounds.left || event.clientX > bounds.right || event.clientY < bounds.top || event.clientY > bounds.bottom) event.currentTarget.close();
});

boot();
loadAppVersion();
setInterval(() => { if (!document.hidden) loadAppVersion(); }, 60 * 60 * 1000);
