import React, { useEffect, useState } from "react";
import { ExternalLink } from "lucide-react";
import { native, nativeAvailable } from "./api";
import { useTranslation } from "./interface-language.mjs";
import { shortCommit } from "./version-check-state.mjs";

// Links only to this repository's fixed pages, and only through the native
// app: without its bridge there is nothing to open, so none is offered.
export function RepositoryLink({ kind, onError, children }) {
  const tr = useTranslation();
  if (!nativeAvailable()) {
    return <span className="repository-link unavailable">{children}<span className="footnote">{tr("请在 Cage 桌面应用中打开此链接")}</span></span>;
  }
  return <button type="button" className="repository-link" onClick={async () => {
    try { await native("appReference", { kind }); }
    catch (error) { onError(error.message); }
  }}>{children}<ExternalLink size={13} aria-hidden="true" /></button>;
}

// What About and Environment show for a published release: a newer build of
// this version names its title, the two commits and how far it leads.
export function ReleaseDetails({ item, build, onError }) {
  const tr = useTranslation();
  const rebuild = item.status === "rebuild_available";
  return <>
    {rebuild && item.releaseName && <p className="about-result-detail">{item.releaseName}</p>}
    {rebuild && <p className="about-result-detail">{tr("构建提交") + " "}<code title={build?.commit || ""}>{shortCommit(build?.commit) || "—"}</code>{" → "}<code title={item.commit}>{shortCommit(item.commit)}</code></p>}
    {rebuild && item.aheadBy > 0 && <p className="footnote">{tr("发行版领先当前构建 {0} 个提交", item.aheadBy)}</p>}
    {rebuild && <p className="footnote">{tr("请前往发布页下载该构建并覆盖安装。")}</p>}
    {item.version && <p className="about-result-detail">{item.version} · {item.prerelease ? tr("预发行版") : tr("正式版")}</p>}
    <RepositoryLink kind="releases" onError={onError}>{tr("查看发行说明与下载")}</RepositoryLink>
  </>;
}

// useCooldown reports whether retryAt is still ahead. It only re-renders when
// the time passes and never schedules a request.
export function useCooldown(retryAt) {
  const [now, setNow] = useState(Date.now);
  const coolingDown = retryAt > now;
  useEffect(() => {
    if (!coolingDown) return;
    const timer = setTimeout(() => setNow(Date.now()), Math.min(60000, Math.max(0, retryAt - Date.now())));
    return () => clearTimeout(timer);
  }, [now, coolingDown, retryAt]);
  return coolingDown;
}
