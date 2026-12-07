import { readFileSync } from "node:fs";
import assert from "node:assert/strict";
import test from "node:test";
import { formatMessage } from "./message-catalog.mjs";
import {
  checkRetryAt,
  componentLabel,
  desktopToolEntry,
  displayVersion,
  indexBased,
  releaseMessage,
  releaseNeedsAttention,
  sourceMessage,
  toolStatusText,
  updateButtonStates,
  versionReasons,
} from "./version-check-state.mjs";

const read = path => readFileSync(new URL(path, import.meta.url), "utf8");
const tr = (source, ...values) => formatMessage(source, ...values);

test("About and Environment read release and source statuses through one mapping", () => {
  assert.equal(releaseMessage({ status: "rebuild_available" }, tr), "同版本有新构建可用");
  assert.equal(releaseMessage({ status: "available" }, tr), "发现新发行版");
  assert.equal(releaseMessage({ status: "current" }, tr), "已是最新发行版（含预发行）");
  assert.equal(releaseMessage({ status: "current", commit: "b".repeat(40) }, tr), "已是最新（含构建核对）");
  assert.equal(releaseMessage({ status: "ahead" }, tr), "当前版本高于最新发行版");
  assert.equal(releaseMessage({ status: "ahead", commit: "b".repeat(40) }, tr), "当前构建的提交领先于同版本发行版");
  assert.equal(releaseMessage({ status: "diverged", commit: "b".repeat(40) }, tr), "当前构建与同版本发行版存在分叉，请核对差异");
  assert.equal(releaseMessage({ status: "missing" }, tr), "暂无可比较的公开发行版");
  assert.equal(releaseMessage({ status: "unknown" }, tr), "当前版本无法比较，请核对发行说明");
  assert.equal(sourceMessage({ status: "available" }, tr), "主分支有新提交");
  assert.equal(sourceMessage({ status: "diverged" }, tr), "当前构建与主分支存在分叉，请核对差异");
  assert.equal(releaseMessage(undefined, tr), "");
  for (const status of ["available", "rebuild_available"]) assert.equal(releaseNeedsAttention({ status }), true);
  for (const status of ["current", "ahead", "diverged", "failed", "missing", "unknown", undefined]) assert.equal(releaseNeedsAttention({ status }), false);
});

test("the cooldown follows the later retry time and ignores malformed times", () => {
  const early = "2026-12-01T00:00:00Z", late = "2026-12-01T00:05:00Z";
  assert.equal(checkRetryAt({ source: { retryAt: early }, release: { retryAt: late } }), Date.parse(late));
  assert.equal(checkRetryAt({ source: { retryAt: "later" } }), 0);
  assert.equal(checkRetryAt(null), 0);
});

test("tool and component statuses render without string comparisons of versions", () => {
  assert.equal(toolStatusText({ status: "update_available", latest: "4.145.0" }, tr), "可更新至 v4.145.0");
  assert.equal(toolStatusText({ status: "update_available", latest: "156.0.8078.129-1~deb13u1" }, tr), "可更新至 156.0.8078.129-1~deb13u1");
  assert.equal(displayVersion("v1.19.15"), "v1.19.15");
  assert.equal(toolStatusText({ status: "current", latest: "4.145.0" }, tr), "已是最新");
  assert.equal(toolStatusText({ status: "unchecked" }, tr), "尚未检查");
  assert.equal(toolStatusText({ status: "unknown", reason: "无法读取已安装的版本。" }, tr), "无法确认");
  assert.equal(toolStatusText({ current: "git version 2.47.3" }, tr), "—");
  assert.equal(componentLabel("recovery_required", tr), "需要恢复");
  assert.equal(componentLabel("update_required", tr), "需要更新");
  assert.equal(componentLabel("stopped", tr), "环境已停止");
  assert.deepEqual(desktopToolEntry({}), { status: "unchecked" });
  assert.deepEqual(desktopToolEntry({ claude_desktop_status: "not_installed" }), { status: "unknown", latest: undefined });
  assert.deepEqual(desktopToolEntry({ claude_desktop_status: "update_available", claude_desktop: { latest: "18.36000.1" } }), { status: "update_available", latest: "18.36000.1" });
});

test("the three update buttons say when everything is already current", () => {
  const current = updateButtonStates({ components_status: "current", tools_status: "current", claude_desktop_status: "current" }, tr);
  assert.deepEqual(current, {
    components: { primary: false, hint: "已是最新" },
    tools: { primary: false, repair: true, hint: "已是最新" },
    desktop: { primary: false, hint: "已是最新" },
  });
  const updates = updateButtonStates({
    components_status: "update_required", tools_status: "update_available", updatable_count: 2,
    claude_desktop_status: "update_available", claude_desktop: { latest: "18.36000.1" },
  }, tr);
  assert.deepEqual(updates, {
    components: { primary: true, hint: "" },
    tools: { primary: true, repair: false, hint: "2 项可更新" },
    desktop: { primary: true, hint: "可更新至 v18.36000.1" },
  });
  assert.equal(updateButtonStates({ components_status: "recovery_required" }, tr).components.primary, true);
  // A controller from before this check reports only the component status.
  assert.deepEqual(updateButtonStates({ components: { status: "update_required" } }, tr), {
    components: { primary: true, hint: "" },
    tools: { primary: false, repair: false, hint: "" },
    desktop: { primary: false, hint: "" },
  });
  for (const status of ["stopped", "unknown"]) {
    assert.deepEqual(updateButtonStates({ components_status: status, tools_status: "unknown", claude_desktop_status: "not_installed" }, tr), {
      components: { primary: false, hint: "" },
      tools: { primary: false, repair: false, hint: "" },
      desktop: { primary: false, hint: "" },
    });
  }
});

test("reasons appear once and the index note only after an APT answer", () => {
  const stopped = "环境未运行，启动后可检查环境工具与 Claude Desktop。";
  const check = { tools_reason: stopped, tools: { chromium: { status: "unknown", reason: stopped }, gh: { reason: "无法读取已安装的版本。" } }, claude_desktop: { reason: stopped } };
  assert.deepEqual(versionReasons(check), [stopped, "无法读取已安装的版本。"]);
  assert.equal(indexBased({ tools: { chromium: { status: "current" } } }), false);
  assert.equal(indexBased({ checked_at: "2026-12-01T00:00:00Z", tools: { chromium: { status: "unknown" } }, claude_desktop_status: "unknown" }), false);
  assert.equal(indexBased({ checked_at: "2026-12-01T00:00:00Z", tools: { chromium: { status: "unknown" } }, claude_desktop_status: "update_available" }), true);
});

test("every catalog renders the new version-check texts without Han leaks", () => {
  const languages = JSON.parse(read("../../internal/uilocale/languages.json")).slice(1);
  const repair = "比对显示环境工具均已是最新。继续将重新检查并修复已安装的工具；请先保存浏览器和编辑器中的内容，浏览器、编辑器会短暂重启。";
  const index = "Chromium 与 Claude Desktop 的可用版本来自环境中上次刷新的软件源索引，更新环境工具时会重新刷新。";
  for (const { id } of languages) {
    const catalog = JSON.parse(read(`./locales/${id}.json`));
    const localize = (source, ...values) => {
      assert.ok(Object.hasOwn(catalog, source), `${id} is missing "${source}"`);
      return formatMessage(catalog[source], ...values);
    };
    const outputs = [
      releaseMessage({ status: "rebuild_available" }, localize),
      releaseMessage({ status: "current", commit: "b".repeat(40) }, localize),
      releaseMessage({ status: "ahead", commit: "b".repeat(40) }, localize),
      releaseMessage({ status: "diverged" }, localize),
      toolStatusText({ status: "update_available", latest: "4.145.0" }, localize),
      toolStatusText({ status: "unknown" }, localize),
      componentLabel("recovery_required", localize),
      ...Object.values(updateButtonStates({ components_status: "current", tools_status: "update_available", updatable_count: 3, claude_desktop_status: "current" }, localize)).map(state => state.hint),
      localize(repair), localize(index), localize("检查最新"), localize("正在核对最新版本…"), localize("核对最新版本"),
    ];
    for (const output of outputs) {
      assert.ok(output.trim(), `${id}: empty output`);
      if (id !== "zh-TW") assert.doesNotMatch(output, /\p{Script=Han}/u, `${id}: ${output}`);
    }
  }
});

test("only the explicit check button asks for the latest versions, with cancellable requests and safe links", () => {
  const page = read("./environment-versions.jsx");
  assert.equal(page.match(/\/environment\/versions\/check/g)?.length, 1);
  const handler = page.slice(page.indexOf("const checkLatest = async () => {"));
  assert.ok(handler.length < page.length && handler.slice(0, 700).includes("/environment/versions/check"), "the check runs only in checkLatest");
  assert.match(page, /onClick=\{checkLatest\}/);
  assert.match(page, /new AbortController\(\)/);
  assert.match(page, /checkRequest\.current\?\.abort\(\)/);
  for (const label of ["更新环境组件", "更新环境工具", "更新 Claude Desktop"]) {
    assert.ok(page.includes(`>{tr("${label}")}</button>`), `${label} keeps its constant accessible name`);
  }
  assert.equal(page.match(/aria-describedby=/g)?.length, 3);
  assert.match(page, /<ReleaseDetails /);
  const about = read("./about-settings.jsx");
  assert.doesNotMatch(about, /const (source|release)Messages/);
  assert.match(about, /from "\.\/release-notice"/);
  assert.match(about, /from "\.\/version-check-state\.mjs"/);
  const notice = read("./release-notice.jsx");
  assert.match(notice, /native\("appReference", \{ kind \}\)/);
  assert.doesNotMatch(notice, /href=\{[^}]*item/);
});
