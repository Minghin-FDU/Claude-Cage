const nextFrame = () => new Promise((resolve) => requestAnimationFrame(() => resolve()));

// The status bar blurs the exit IP and location but reveals them on hover or
// keyboard focus. While the desktop shell captures the page, the root carries
// data-capturing-screenshot, which appearance.css uses to keep them blurred;
// two animation frames let that state paint first. A press during a capture is
// ignored so one capture cannot unmark another.
export function privacyScreenshot({ native, root = document.documentElement, frame = nextFrame }) {
  let capturing = false;
  return async () => {
    if (capturing) return false;
    capturing = true;
    root.dataset.capturingScreenshot = "true";
    try {
      await frame();
      await frame();
      await native("captureScreenshot");
      return true;
    } finally {
      delete root.dataset.capturingScreenshot;
      capturing = false;
    }
  };
}
