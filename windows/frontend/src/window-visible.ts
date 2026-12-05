// Wails hides the window with ShowWindow(SW_HIDE) when it goes to the tray.
// WebView2 keeps document.visibilityState "visible" in that state, so the DOM
// signal alone cannot tell the pages to stop polling and re-rendering. The Go
// side pushes the real Win32 visibility once a second; App.vue is the single
// subscriber and updates this shared flag.
//
// A plain module value (rather than a reactive ref) is enough: polls read a
// boolean once per tick, and the show-again refresh is delivered through
// watchWindowVisibility. The Go event repeats once a second rather than only
// on change, so a renderer that registers late still converges; setWindowVisible
// suppresses repeats before they can wake any listener.

let nativeVisible = true;

type Listener = () => void;
const listeners = new Set<Listener>();

export function setWindowVisible(visible: boolean): void {
  if (nativeVisible === visible) return;
  nativeVisible = visible;
  // CSS animations keep running while the window is hidden to the tray.
  // Pausing them removes a constant compositor cost with no visual effect.
  document.documentElement.classList.toggle("ys-window-hidden", !visible);
  for (const fn of listeners) fn();
}

export function isWindowVisible(): boolean {
  // The native flag covers the tray; the DOM flag covers an ordinary minimise,
  // where WebView2 does flip visibilityState.
  return nativeVisible && document.visibilityState === "visible";
}

// watchWindowVisibility fires on both signals. The callback decides what to do
// through isWindowVisible(); the returned function unsubscribes from both.
export function watchWindowVisibility(fn: Listener): () => void {
  document.addEventListener("visibilitychange", fn);
  listeners.add(fn);
  return () => {
    document.removeEventListener("visibilitychange", fn);
    listeners.delete(fn);
  };
}
