import React, { useEffect, useRef, useState } from "react";
import { LoaderCircle, RefreshCw } from "lucide-react";
import { api } from "./api";
import { getClientContext } from "./client-context.mjs";
import "./about-settings.css";
import { activeInterfaceLanguage, useTranslation } from "./interface-language.mjs";
import { localizeBackendMessage } from "./backend-message.mjs";
import { ReleaseDetails, RepositoryLink, useCooldown } from "./release-notice";
import { checkRetryAt, noteRetryAt, releaseMessage, retryDeadline, shortCommit, sourceMessage } from "./version-check-state.mjs";

function CheckResult({ label, item, source, build, onError }) {
  const tr = useTranslation();
  return <section className="about-result" aria-label={tr(label)}>
    <h4>{tr(label)}</h4>
    {!item ? <p className="footnote">{tr("尚未检查")}</p> : <>
      <p className={item.error ? "error-message" : "about-result-status"}>
        {item.error
          ? localizeBackendMessage(item.error, tr)
          : source ? sourceMessage(item, tr) : releaseMessage(item, tr)}
      </p>
      {item.retryAt && <p className="footnote">{tr("可于") + " "}{new Date(item.retryAt).toLocaleString(activeInterfaceLanguage())}{" " + tr("后重试")}</p>}
      {source && item.commit && <p className="about-result-detail">{tr("主分支提交") + " "}<code title={item.commit}>{shortCommit(item.commit)}</code></p>}
      {source && item.status === "available" && item.aheadBy > 0 && <p className="footnote">{tr("主分支新增") + " "}{item.aheadBy}{" " + tr("个提交")}</p>}
      {!source && item.status === "current" && item.commit && <p className="about-result-detail">{tr("构建提交") + " "}<code title={item.commit}>{shortCommit(item.commit)}</code></p>}
      {source
        ? <RepositoryLink kind="source" onError={onError}>{tr("查看源码提交")}</RepositoryLink>
        : <ReleaseDetails item={item} build={build} onError={onError} />}
    </>}
  </section>;
}

export function AboutSettings() {
  const tr = useTranslation();
  const [build, setBuild] = useState(null);
  const [result, setResult] = useState(null);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // Environment's 检查最新 asks the same update source and shares its deadline.
  const connection = getClientContext().connection_id;
  const retryAt = Math.max(checkRetryAt(result), retryDeadline(connection));
  const coolingDown = useCooldown(retryAt);
  const request = useRef(null);
  useEffect(() => {
    const controller = new AbortController();
    api("/client/about", undefined, undefined, {}, { signal: controller.signal })
      .then(setBuild).catch(error => { if (!controller.signal.aborted) setError(error.message); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => { controller.abort(); request.current?.abort(); };
  }, []);
  const check = async () => {
    if (request.current || retryDeadline(connection) > Date.now()) return;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true); setError(""); setResult(null);
    try {
      const next = await api("/client/about", {}, undefined, {}, { signal: controller.signal });
      noteRetryAt(connection, checkRetryAt(next));
      setBuild(next.build); setResult(next);
    } catch (error) { if (!controller.signal.aborted) setError(error.message); }
    finally {
      request.current = null;
      if (!controller.signal.aborted) setBusy(false);
    }
  };
  return <section className="about-settings" aria-label={tr("关于 Cage")}>
    <div className="section-title"><h3>{tr("关于")}</h3><p>{tr("Cage 的版本与更新信息")}</p></div>
    <dl className="about-build">
      <div><dt>{tr("软件版本")}</dt><dd>{loading ? tr("正在读取…") : build?.version || tr("未知")}</dd></div>
      <div><dt>{tr("构建提交")}</dt><dd>{build?.commit ? <code title={build.commit}>{shortCommit(build.commit)}</code> : loading ? tr("正在读取…") : tr("未记录")}</dd></div>
    </dl>
    {build?.modified && <p className="footnote">{tr("此构建包含未提交的修改，提交核对仅反映已记录的提交。")}</p>}
    <div className="about-check-actions">
      <button className="secondary-button" onClick={check} disabled={busy || coolingDown}>
        {busy ? <LoaderCircle size={15} className="spin" /> : <RefreshCw size={15} />}
        {busy ? tr("正在检查…") : coolingDown ? tr("等待重试") : tr("检测更新")}
      </button>
      {result?.checkedAt
        ? <span className="footnote">{tr("检查时间：")}{new Date(result.checkedAt).toLocaleString(activeInterfaceLanguage())}</span>
        : coolingDown && <span className="footnote">{tr("可于") + " "}{new Date(retryAt).toLocaleString(activeInterfaceLanguage())}{" " + tr("后重试")}</span>}
    </div>
    <p className="footnote">{tr("优先通过主机网络与系统代理检查主分支提交和最新发行版，包含预发行版；主机连接失败时尝试 Cage 所选代理。检查后可前往发布页下载。")}</p>
    {busy && <p role="status">{tr("正在核对源码提交与发行版…")}</p>}
    {error && <p className="error-message" role="alert">{localizeBackendMessage(error, tr)}</p>}
    <div className="about-results" aria-live="polite" aria-busy={busy}>
      <CheckResult label={tr("源码更新")} item={result?.source} source onError={setError} />
      <CheckResult label={tr("发行版更新（含预发行）")} item={result?.release} build={build} onError={setError} />
    </div>
  </section>;
}
