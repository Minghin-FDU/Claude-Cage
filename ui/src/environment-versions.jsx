import React, { useEffect, useId, useRef, useState } from "react";
import { api } from "./api";
import { getClientContext } from "./client-context.mjs";
import { LoaderCircle, RefreshCw } from "lucide-react";
import { CLAUDE_DESKTOP_UPDATE_CONFIRM } from "./account-desktop-state.mjs";
import { SafetyMessage } from "./safety-message";
import { activeInterfaceLanguage, useTranslation } from "./interface-language.mjs";
import { localizeBackendMessage } from "./backend-message.mjs";
import { ReleaseDetails, useCooldown } from "./release-notice";
import {
  checkRetryAt, componentLabel, desktopToolEntry, indexBased, latestRequest, noteRetryAt, releaseMessage, releaseNeedsAttention,
  retryDeadline, shortCommit, toolStatusText, updateActions, updateButtonStates, updateConfirm, versionReasons,
} from "./version-check-state.mjs";

export function EnvironmentVersions({ status, onConfirm }) {
  const tr = useTranslation();
  const [data, setData] = useState(null), [desktop, setDesktop] = useState(null), [error, setError] = useState(""), [loading, setLoading] = useState(false), [starting, setStarting] = useState(false);
  const [checking, setChecking] = useState(false), [, setRetryNoted] = useState(0);
  // Readings, the check included, share one request slot: a newer one, or a
  // change of the environment, drops whatever the older one answers.
  const requests = useRef(null);
  if (!requests.current) requests.current = latestRequest();
  const connection = getClientContext().connection_id;
  const retryAt = retryDeadline(connection);
  const coolingDown = useCooldown(retryAt);
  const hintId = useId();
  const readDesktop = signal => status.vm_running ? api("/claude-desktop", undefined, undefined, {}, { signal }).catch(() => null) : Promise.resolve(null);
  const refresh = async () => {
    const request = requests.current.start();
    setLoading(true); setChecking(false);
    try {
      const [versions, desktopState] = await Promise.all([api("/environment/versions", undefined, undefined, {}, { signal: request.signal }), readDesktop(request.signal)]);
      if (!request.live()) return;
      setData(versions);
      setDesktop(desktopState?.installed ? desktopState : null);
      setError("");
    } catch (e) { if (request.live()) setError(e.message); }
    finally {
      if (request.live()) setLoading(false);
      request.finish();
    }
  };
  useEffect(() => {
    // Whatever was read or checked answered for the environment as it was.
    refresh();
  }, [status.vm_running, status.job?.running]);
  useEffect(() => () => requests.current.cancel(), []);
  // The only request that leaves this computer or the environment, and only on click.
  const checkLatest = async () => {
    if (retryDeadline(connection) > Date.now()) return;
    const request = requests.current.start();
    setChecking(true); setLoading(false); setError("");
    try {
      const next = await api("/environment/versions/check", {}, undefined, {}, { signal: request.signal });
      noteRetryAt(connection, checkRetryAt(next.app));
      setRetryNoted(n => n + 1);
      if (!request.live()) return;
      setData(next);
    } catch (e) { if (request.live()) setError(e.message); }
    finally {
      if (request.live()) setChecking(false);
      request.finish();
    }
  };
  const busy = Boolean(status.job?.running) || starting;
  const states = updateButtonStates(data, tr);
  const actions = updateActions({ status, versions: data, loading, checking, starting });
  const update = async (tools) => {
    if (!(await onConfirm(updateConfirm(tools, states)))) return;
    setStarting(true); setError("");
    try { await api(tools ? "/environment/tools" : "/environment/update", {}); }
    catch (e) { setError(e.message); }
    finally { setStarting(false); }
  };
  const updateDesktop = async () => {
    const wasRunning = Boolean(desktop?.any_running ?? desktop?.running);
    if (wasRunning && !(await onConfirm(CLAUDE_DESKTOP_UPDATE_CONFIRM))) return;
    setStarting(true); setError("");
    try {
      let job = await api("/claude-desktop/update", {});
      while (job?.running) {
        await new Promise((resolve) => setTimeout(resolve, 500));
        job = await api("/agent/jobs/" + job.id);
      }
      if (job?.error || job?.canceled) throw new Error(job.error || tr("操作已取消"));
      await refresh();
    } catch (e) {
      setError(e.message);
      const latest = await readDesktop();
      setDesktop(latest?.installed ? latest : null);
    } finally {
      setStarting(false);
    }
  };
  const toolNames = { chromium: "浏览器", code_server: "文件编辑器", claude: "Claude Code", mise: "工具版本管理器", node: "Node.js", python: "Python", git: "Git", gh: "GitHub CLI", proxy: "代理核心" };
  const toolRows = data?.tools ? Object.entries(toolNames).filter(([key]) => data.tools[key]) : [];
  const release = data?.app?.release;
  const reasons = versionReasons(data).filter(reason => reason !== data?.error);
  const hint = (name, attention) => states[name].hint && <span id={`${hintId}-${name}`} className={attention ? "environment-update-hint attention" : "environment-update-hint"}>{states[name].hint}</span>;
  const describedBy = name => states[name].hint ? `${hintId}-${name}` : undefined;
  return (
    <section className="environment-versions" aria-label={tr("环境版本")}>
      <h4>{tr("版本与组件")}</h4>
      <div className="setting-summary-row"><span>{tr("控制服务")}</span><strong>{data?.controller?.version || "—"}</strong></div>
      <div className="setting-summary-row"><span>{tr("构建提交")}</span><strong>{data?.build ? (data.build.commit ? <code title={data.build.commit}>{shortCommit(data.build.commit)}</code> : tr("未记录")) : (loading ? tr("正在读取…") : "—")}</strong></div>
      {data?.build?.modified && <p className="footnote">{tr("此构建包含未提交的修改，提交核对仅反映已记录的提交。")}</p>}
      <div className="setting-summary-row"><span>{tr("环境组件")}</span><strong>{componentLabel(data?.components_status || data?.components?.status, tr) || (loading ? tr("正在读取…") : tr("暂时无法确认"))}</strong></div>
      <div className="environment-version-check">
        <button onClick={checkLatest} disabled={checking || coolingDown || loading || busy} aria-busy={checking}>
          {checking ? <LoaderCircle size={14} className="spin" aria-hidden="true" /> : <RefreshCw size={14} aria-hidden="true" />}
          {checking ? tr("正在检查…") : coolingDown ? tr("等待重试") : tr("检查最新")}
        </button>
        {coolingDown
          ? <span className="footnote">{tr("可于") + " "}{new Date(retryAt).toLocaleString(activeInterfaceLanguage())}{" " + tr("后重试")}</span>
          : data?.checked_at && <span className="footnote">{tr("检查时间：")}{new Date(data.checked_at).toLocaleString(activeInterfaceLanguage())}</span>}
      </div>
      {checking && <p role="status">{tr("正在核对最新版本…")}</p>}
      {release && (release.error
        ? <p className="error-message">{localizeBackendMessage(release.error, tr)}</p>
        : releaseNeedsAttention(release)
          ? <div className="environment-release-notice" role="status"><strong>{releaseMessage(release, tr)}</strong><ReleaseDetails item={release} build={data.app.build} onError={setError} /></div>
          : <p className="footnote">{releaseMessage(release, tr)}{release.status === "current" && release.commit && <>{" · "}<code title={release.commit}>{shortCommit(release.commit)}</code></>}</p>)}
      {(toolRows.length > 0 || desktop?.installed) && <table className="environment-tool-table">
        <thead><tr><th>{tr("工具")}</th><th>{tr("当前版本")}</th><th>{tr("受管版本")}</th><th>{tr("状态")}</th></tr></thead>
        <tbody>
          {toolRows.map(([key, name]) => <tr key={key}><td>{tr(name)}</td><td>{data.tools[key]?.current || "—"}</td><td>{tr(data.tools[key]?.required || "—")}</td><td>{toolStatusText(data.tools[key], tr)}</td></tr>)}
          {desktop?.installed && <tr key="claude-desktop"><td>Claude Desktop</td><td>{desktop.version ? `v${desktop.version}` : "—"}</td><td>{tr("官方软件源")}</td><td>{toolStatusText(desktopToolEntry(data), tr)}</td></tr>}
        </tbody>
      </table>}
      {reasons.map(reason => <p key={reason} className="footnote"><SafetyMessage message={reason} /></p>)}
      {indexBased(data) && <p className="footnote">{tr("Chromium 与 Claude Desktop 的可用版本来自环境中上次刷新的软件源索引，更新环境工具时会重新刷新。")}</p>}
      {(error || data?.error) && <p role="alert" className="error-message"><SafetyMessage message={error || data.error} /></p>}
      <div className="environment-version-actions">
        {/* Fixed labels keep the buttons in place; hints only describe them. */}
        <button disabled={loading || busy || checking} aria-busy={loading} onClick={refresh}><RefreshCw size={14} className={loading ? "spin" : undefined} aria-hidden="true" />{tr("刷新版本")}</button>
        <span className="environment-update-action">
          <button className={states.components.primary ? "primary" : undefined} disabled={!actions.components} aria-describedby={describedBy("components")} onClick={() => update(false)}>{tr("更新环境组件")}</button>
          {hint("components", false)}
        </span>
        <span className="environment-update-action">
          <button className={states.tools.primary && actions.tools ? "primary" : undefined} disabled={!actions.tools} aria-describedby={describedBy("tools")} onClick={() => update(true)}>{tr("更新环境工具")}</button>
          {hint("tools", states.tools.primary)}
        </span>
        {desktop?.installed && <span className="environment-update-action">
          <button className={states.desktop.primary ? "primary" : undefined} disabled={!actions.desktop} aria-describedby={describedBy("desktop")} onClick={updateDesktop}>{tr("更新 Claude Desktop")}</button>
          {hint("desktop", states.desktop.primary)}
        </span>}
      </div>
      <p className="field-help">{tr("组件更新保留虚拟磁盘与终端。工具更新需先启动环境并同步组件，依赖通过已选代理下载；无需放行业务网络，也不会自动恢复已暂停的外网。")}</p>
    </section>
  );
}
