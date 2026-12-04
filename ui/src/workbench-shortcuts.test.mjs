import assert from "node:assert/strict";
import test from "node:test";
import { resolveWorkbenchShortcut, terminalZoomAction } from "./workbench-shortcuts.mjs";

const ctrl = (key, extra = {}) => ({ key, ctrlKey: true, altKey: false, metaKey: false, shiftKey: false, ...extra });
const cmd = (key, extra = {}) => ({ key, ctrlKey: false, altKey: false, metaKey: true, shiftKey: false, ...extra });

test("Windows/Linux terminal preserves Ctrl+W/D/L/O/T/H for shell and CLI apps", () => {
  const ctx = { isMac: false, inTerminal: true, hasCurrentTab: true, switchTabCount: 3 };
  for (const key of ["w", "d", "l", "o", "t", "h"]) {
    assert.equal(resolveWorkbenchShortcut(ctrl(key), ctx), null, `Ctrl+${key} must reach terminal`);
  }
  // Safe non-colliding workbench shortcuts still work from terminal.
  assert.deepEqual(resolveWorkbenchShortcut(ctrl(","), ctx), { type: "open-settings" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("Enter", { shiftKey: true }), ctx), { type: "new-terminal" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("W", { shiftKey: true }), ctx), { type: "close-tab" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("Tab"), ctx), { type: "switch-relative", direction: 1 });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("Tab", { shiftKey: true }), ctx), { type: "switch-relative", direction: -1 });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("PageUp"), ctx), { type: "switch-relative", direction: -1 });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("PageDown"), ctx), { type: "switch-relative", direction: 1 });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("2"), ctx), { type: "switch-index", digit: 2 });
});

test("Windows/Linux remote desktop and plugin desktop apps keep Ctrl+W and Ctrl+, inside guest", () => {
  const pluginDesktop = { isMac: false, hasModal: true, inDesktopPane: true, hasCurrentTab: true };
  for (const key of ["w", ",", "o", "t", "d", "h", "l"]) {
    assert.equal(resolveWorkbenchShortcut(ctrl(key), pluginDesktop), null, `Ctrl+${key} must reach desktop app`);
  }
  // Regular settings/management modal without a desktop pane still closes on Ctrl+W.
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("w"), { isMac: false, hasModal: true, inDesktopPane: false }), { type: "close-modal" });
});

test("macOS keeps Cmd shortcuts in terminal and browser", () => {
  const ctx = { isMac: true, inTerminal: true, hasCurrentTab: true, switchTabCount: 3 };
  assert.deepEqual(resolveWorkbenchShortcut(cmd("w"), ctx), { type: "close-tab" });
  assert.deepEqual(resolveWorkbenchShortcut(cmd("t"), ctx), { type: "new-page" });
  assert.deepEqual(resolveWorkbenchShortcut(cmd("o"), ctx), { type: "open-project" });
  assert.deepEqual(resolveWorkbenchShortcut(cmd("y"), ctx), { type: "show-history" });
  assert.deepEqual(resolveWorkbenchShortcut(cmd(","), ctx), { type: "open-settings" });
  assert.equal(resolveWorkbenchShortcut(ctrl("w"), ctx), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("d"), ctx), null);
});

test("browser on Windows keeps Ctrl+T/W/L/D/H/Shift+O/Shift+N and rejects Shift variants where unintended", () => {
  const ctx = { isMac: false, hasCurrentTab: true, switchTabCount: 2 };
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("t"), ctx), { type: "new-page" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("w"), ctx), { type: "close-tab" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("l"), ctx), { type: "focus-address" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("d"), ctx), { type: "add-favorite" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("h"), ctx), { type: "show-history" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("O", { shiftKey: true }), ctx), { type: "show-favorites" });
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("N", { shiftKey: true }), ctx), { type: "new-incognito" });
  assert.equal(resolveWorkbenchShortcut(ctrl("D", { shiftKey: true }), ctx), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("L", { shiftKey: true }), ctx), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("W", { shiftKey: true }), ctx), null);
});

test("terminalZoomAction handles shifted Windows Ctrl+Shift+-/_/+ and 0/) reset", () => {
  assert.equal(terminalZoomAction({ key: "_", code: "Minus" }), "out");
  assert.equal(terminalZoomAction({ key: "-", code: "Minus" }), "out");
  assert.equal(terminalZoomAction({ key: "-", code: "NumpadSubtract" }), "out");
  assert.equal(terminalZoomAction({ key: "+", code: "Equal" }), "in");
  assert.equal(terminalZoomAction({ key: "=", code: "Equal" }), "in");
  assert.equal(terminalZoomAction({ key: ")", code: "Digit0" }), "reset");
  assert.equal(terminalZoomAction({ key: "0", code: "Digit0" }), "reset");
  assert.equal(terminalZoomAction({ key: "f", code: "KeyF" }), null);
});

test("non-Latin shortcuts preserve terminal ownership and respect the active layout", () => {
  const terminal = {isMac:false, inTerminal:true, hasCurrentTab:true};
  assert.equal(resolveWorkbenchShortcut(ctrl("ц", {code:"KeyW"}), terminal), null);
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("Ц", {code:"KeyW", shiftKey:true}), terminal), {type:"close-tab"});
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("б", {code:"Comma"}), terminal), {type:"open-settings"});
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("е", {code:"KeyT"}), {isMac:false}), {type:"new-page"});
  assert.equal(resolveWorkbenchShortcut(ctrl("Dead", {code:"KeyT"}), {isMac:false}), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("е", {code:"KeyT", isComposing:true}), {isMac:false}), null);
});

test("capture screenshot uses Ctrl+Shift+S on Windows/Linux and Cmd+Shift+S on macOS only when enabled", () => {
  const on = { screenshotShortcut: true };
  const capture = { type: "capture-screenshot" };
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("S", { shiftKey: true }), { ...on, isMac: false }), capture);
  assert.deepEqual(resolveWorkbenchShortcut(cmd("s", { shiftKey: true }), { ...on, isMac: true }), capture);
  assert.deepEqual(resolveWorkbenchShortcut(ctrl("Ы", { code: "KeyS", shiftKey: true }), { ...on, isMac: false }), capture);
  assert.equal(resolveWorkbenchShortcut(ctrl("S", { shiftKey: true }), { isMac: false }), null);
  assert.equal(resolveWorkbenchShortcut(cmd("s", { shiftKey: true }), { isMac: true }), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("s"), { ...on, isMac: false }), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("S", { shiftKey: true }), { ...on, isMac: true }), null);
  assert.equal(resolveWorkbenchShortcut(cmd("s", { shiftKey: true }), { ...on, isMac: false }), null);
  assert.equal(resolveWorkbenchShortcut(ctrl("S", { shiftKey: true, altKey: true }), { ...on, isMac: false }), null);
});

test("capture screenshot works from terminals and modals but leaves desktop panes, dialogs and text editing alone", () => {
  const capture = { type: "capture-screenshot" };
  const press = ctrl("S", { shiftKey: true });
  const on = { isMac: false, screenshotShortcut: true, hasCurrentTab: true, switchTabCount: 3 };
  assert.deepEqual(resolveWorkbenchShortcut(press, { ...on, inTerminal: true }), capture);
  assert.deepEqual(resolveWorkbenchShortcut(press, { ...on, hasModal: true }), capture);
  assert.equal(resolveWorkbenchShortcut(ctrl("s"), { ...on, inTerminal: true }), null);
  for (const context of [
    { inDesktopPane: true }, { inDesktopPane: true, hasModal: true }, { inEnvironmentDialog: true },
    { inBrowserDialog: true }, { hasDialog: true },
    { hasProjectDialog: true, hasModal: true }, { hasRename: true, hasModal: true },
  ]) {
    assert.equal(resolveWorkbenchShortcut(press, { ...on, ...context }), null, JSON.stringify(context));
  }
  assert.equal(resolveWorkbenchShortcut(cmd("s", { shiftKey: true }), { isMac: true, screenshotShortcut: true, inDesktopPane: true }), null);
});
