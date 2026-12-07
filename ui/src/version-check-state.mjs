// One mapping from the backend's version-check statuses to text, shared by
// About and Environment, and the update-button hints derived from it. The
// comparisons themselves stay in the backend.

export const shortCommit = commit => (typeof commit === "string" ? commit.slice(0, 12) : "");

// A plain release number reads as "v1.2.3"; Debian revisions stay as reported.
export const displayVersion = value => (/^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$/.test(value || "") ? `v${value}` : value || "");

export function sourceMessage(item, tr) {
  switch (item?.status) {
    case "current": return tr("已与主分支同步");
    case "available": return tr("主分支有新提交");
    case "ahead": return tr("当前构建的提交领先于主分支");
    case "diverged": return tr("当前构建与主分支存在分叉，请核对差异");
    case "unknown": return tr("此构建缺少提交信息，无法核对是否最新");
  }
  return "";
}

// A release item with a commit was compared build to build.
export function releaseMessage(item, tr) {
  switch (item?.status) {
    case "current": return item.commit ? tr("已是最新（含构建核对）") : tr("已是最新发行版（含预发行）");
    case "rebuild_available": return tr("同版本有新构建可用");
    case "available": return tr("发现新发行版");
    case "ahead": return item.commit ? tr("当前构建的提交领先于同版本发行版") : tr("当前版本高于最新发行版");
    case "diverged": return tr("当前构建与同版本发行版存在分叉，请核对差异");
    case "unknown": return tr("当前版本无法比较，请核对发行说明");
    case "missing": return tr("暂无可比较的公开发行版");
  }
  return "";
}

export const releaseNeedsAttention = item => item?.status === "available" || item?.status === "rebuild_available";

// The later retryAt of a check's source and release items, or 0.
export const checkRetryAt = check => Math.max(Date.parse(check?.source?.retryAt || "") || 0, Date.parse(check?.release?.retryAt || "") || 0);

export function componentLabel(status, tr) {
  switch (status) {
    case "current": return tr("已同步");
    case "update_required": return tr("需要更新");
    case "recovery_required": return tr("需要恢复");
    case "stopped": return tr("环境已停止");
    case "unknown": return tr("暂时无法确认");
  }
  return "";
}

export function toolStatusText(entry, tr) {
  switch (entry?.status) {
    case "current": return tr("已是最新");
    case "update_available": return entry.latest ? tr("可更新至 {0}", displayVersion(entry.latest)) : tr("可更新");
    case "unknown": return tr("无法确认");
    case "unchecked": return tr("尚未检查");
  }
  return "—";
}

// Claude Desktop's row reads like a tool; "not_installed" only reaches it when
// the page still shows an installation the check no longer finds.
export function desktopToolEntry(versions) {
  const status = versions?.claude_desktop_status;
  return status ? { status: status === "not_installed" ? "unknown" : status, latest: versions.claude_desktop?.latest } : { status: "unchecked" };
}

export const versionReasons = versions => [...new Set([versions?.tools_reason, ...Object.values(versions?.tools ?? {}).map(entry => entry?.reason), versions?.claude_desktop?.reason].filter(Boolean))];

// Chromium and Claude Desktop answers come from the environment's APT index.
export const indexBased = versions => Boolean(versions?.checked_at) && [versions.tools?.chromium?.status, versions.claude_desktop_status].some(status => status === "current" || status === "update_available");

export function updateButtonStates(versions, tr) {
  const components = versions?.components_status || versions?.components?.status, tools = versions?.tools_status, desktop = versions?.claude_desktop_status;
  return {
    components: { primary: components === "update_required" || components === "recovery_required", hint: components === "current" ? tr("已是最新") : "" },
    tools: {
      primary: tools === "update_available", repair: tools === "current",
      hint: tools === "update_available" ? tr("{0} 项可更新", versions.updatable_count || 0) : tools === "current" ? tr("已是最新") : "",
    },
    desktop: {
      primary: desktop === "update_available",
      hint: desktop === "update_available" ? tr("可更新至 {0}", displayVersion(versions.claude_desktop?.latest)) : desktop === "current" ? tr("已是最新") : "",
    },
  };
}
