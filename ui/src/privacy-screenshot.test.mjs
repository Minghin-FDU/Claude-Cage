import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { privacyScreenshot } from "./privacy-screenshot.mjs";

const settle = () => new Promise((resolve) => setImmediate(resolve));

// A fake root and frames record whether the page was marked at each step.
function fixture(nativeResult) {
  const root = { dataset: {} };
  const events = [];
  const capture = privacyScreenshot({
    root,
    frame: async () => { events.push(`frame:${root.dataset.capturingScreenshot}`); },
    native: (action) => { events.push(`${action}:${root.dataset.capturingScreenshot}`); return nativeResult(); },
  });
  return { root, events, capture };
}

test("the page stays marked through two frames and the native capture, then the mark clears", async () => {
  const { root, events, capture } = fixture(async () => true);
  assert.equal(await capture(), true);
  assert.deepEqual(events, ["frame:true", "frame:true", "captureScreenshot:true"]);
  assert.equal("capturingScreenshot" in root.dataset, false);
});

test("a native call that throws still clears the mark, and the next press captures again", async () => {
  let calls = 0;
  const { root, events, capture } = fixture(() => {
    if (++calls === 1) throw new Error("native bridge unavailable");
    return Promise.resolve(true);
  });
  await assert.rejects(capture(), /native bridge unavailable/);
  assert.equal("capturingScreenshot" in root.dataset, false);
  assert.equal(await capture(), true);
  assert.equal("capturingScreenshot" in root.dataset, false);
  assert.deepEqual(events.filter((e) => e.startsWith("captureScreenshot")), ["captureScreenshot:true", "captureScreenshot:true"]);
});

test("a rejected capture clears the mark and keeps the shell's message for the error toast", async () => {
  const { root, capture } = fixture(() => Promise.reject(new Error("未能复制截图到剪贴板，请重试")));
  await assert.rejects(capture(), { message: "未能复制截图到剪贴板，请重试" });
  assert.equal("capturingScreenshot" in root.dataset, false);
});

test("a press during a capture is ignored and does not unmark the capture in progress", async () => {
  let finish;
  const { root, events, capture } = fixture(() => new Promise((resolve) => { finish = resolve; }));
  const first = capture();
  assert.equal(await capture(), false);
  await settle();
  assert.equal(root.dataset.capturingScreenshot, "true");
  finish(true);
  assert.equal(await first, true);
  assert.equal("capturingScreenshot" in root.dataset, false);
  assert.equal(events.filter((e) => e.startsWith("captureScreenshot")).length, 1);
});

test("while capturing, hover and keyboard focus cannot reveal the status bar values", () => {
  const css = readFileSync(new URL("./appearance.css", import.meta.url), "utf8");
  const capture = /:root\[data-capturing-screenshot="true"\] \.status-network-value,\s*:root\[data-capturing-screenshot="true"\] \.status-bar button:hover \.status-network-value,\s*:root\[data-capturing-screenshot="true"\] \.status-bar button:focus-visible \.status-network-value \{\s*filter: blur\(5px\);\s*transition: none;\s*\}/.exec(css);
  const reveal = /button:focus-visible \.status-network-value \{\s*filter: none;/.exec(css);
  assert.ok(capture && reveal);
  // Same specificity (0,5,1) as the reveal rule, so it must come later to win.
  assert.ok(capture.index > reveal.index);
});
