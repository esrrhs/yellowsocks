<script lang="ts" setup>
import { computed, onMounted, onUnmounted, ref, type Component } from "vue";
import Home from "./views/Home.vue";
import Connections from "./views/Connections.vue";
import Nodes from "./views/Nodes.vue";
import Logs from "./views/Logs.vue";
import Stats from "./views/Stats.vue";
import Settings from "./views/Settings.vue";
import About from "./views/About.vue";
import { EngineStatus, Ping, StartEngine, StopEngine } from "../wailsjs/go/guiapp/App";
import { EventsOn } from "../wailsjs/runtime/runtime";
import { t, type MsgKey } from "./i18n";
import { isWindowVisible, setWindowVisible, watchWindowVisibility } from "./window-visible";

// Drawn, not typed. The previous icons were the Unicode glyphs ⌂ ⇄ ☰ ⚙ ⓘ,
// which come from whatever font the system falls back to: different weights,
// different baselines, and instantly recognisable as decoration rather than
// design. These are 16px stroke paths on a shared grid, so they all sit on the
// same baseline and take their colour from the nav item.
const pages: { id: string; key: MsgKey; paths: string[] }[] = [
  {
    id: "home",
    key: "nav.home",
    paths: ["M2.5 3.5h4.5v4.5H2.5z", "M9 3.5h4.5v4.5H9z", "M2.5 9h4.5v4.5H2.5z", "M9 9h4.5v4.5H9z"],
  },
  {
    id: "connections",
    key: "nav.connections",
    paths: ["M2.5 6h11", "M10.5 3.5 13 6l-2.5 2.5", "M13.5 10h-11", "M5.5 7.5 3 10l2.5 2.5"],
  },
  {
    id: "nodes",
    key: "nav.nodes",
    paths: ["M2.5 2.5h4.5v4.5H2.5z", "M9 9h4.5v4.5H9z", "M5.5 5l3.5 4"],
  },
  {
    id: "logs",
    key: "nav.logs",
    paths: ["M2.5 4h11", "M2.5 8h11", "M2.5 12h6.5"],
  },
  {
    id: "settings",
    key: "nav.settings",
    paths: ["M3.5 2.5v11", "M8 2.5v11", "M12.5 2.5v11", "M1.5 6h4", "M6 10h4", "M11 4.5h4"],
  },
  {
    id: "stats",
    key: "nav.stats",
    paths: ["M3 13.5V9", "M8 13.5V3.5", "M13 13.5V6.5"],
  },
  {
    id: "about",
    key: "nav.about",
    paths: ["M8 2.6a5.4 5.4 0 1 0 0 10.8 5.4 5.4 0 1 0 0-10.8", "M8 7.2v4", "M8 4.9v.8"],
  },
];
const current = ref("home");

// The sidebar's start/stop control follows the engine on its own
// subscription: the button lives on every page, and the status event is the
// same feed the home page listens to.
const engRunning = ref(false);
const engBusy = ref(false);

async function toggleEngine() {
  if (engBusy.value) return;
  engBusy.value = true;
  try {
    if (engRunning.value) await StopEngine();
    else await StartEngine();
  } catch {
    // failures surface through the engine:status event's error field and
    // the home page's banner; the button just follows the state
  } finally {
    engBusy.value = false;
  }
}

// One instance per page, kept alive across tab switches. The old v-if chain
// tore the view down and rebuilt it on every switch, so the page came back
// with its state reset -- traffic counters at 0 until the first poll, the
// option chips dark until each getter had answered in turn. KeepAlive keeps
// the state (and the scroll position, the search box, the selected
// sub-tab) and the views refresh themselves through onActivated.
const views: Record<string, Component> = {
  home: Home,
  connections: Connections,
  nodes: Nodes,
  logs: Logs,
  settings: Settings,
  stats: Stats,
  about: About,
};
const view = computed<Component>(() => views[current.value] ?? About);

// Theme: the preference is stored, the resolved value comes from the OS when
// the preference is "system". WebView2 reports the OS setting through
// prefers-color-scheme, so no Win32 call is needed.
type ThemeMode = "system" | "dark" | "light";
const themeMode = ref<ThemeMode>(
  (localStorage.getItem("ys-theme") as ThemeMode) || "system",
);

const themes: { id: ThemeMode; key: MsgKey }[] = [
  { id: "system", key: "theme.system" },
  { id: "dark", key: "theme.dark" },
  { id: "light", key: "theme.light" },
];

const mq = window.matchMedia("(prefers-color-scheme: dark)");

function applyTheme() {
  const sysDark = mq.matches;
  const dark = themeMode.value === "dark" || (themeMode.value === "system" && sysDark);
  document.documentElement.dataset.theme = dark ? "dark" : "light";
  // The native window chrome is drawn by WebView2, not CSS; the page
  // background has to match or the edges flash during resize.
  document.documentElement.style.colorScheme = dark ? "dark" : "light";
}

function setTheme(m: ThemeMode) {
  themeMode.value = m;
  localStorage.setItem("ys-theme", m);
  applyTheme();
}

// Applied during setup, not onMounted: the first paint must already have the
// right theme or a light-theme user sees a dark flash on every launch.
applyTheme();

let heartbeat: number | undefined;
let offVisibility: (() => void) | undefined;
let offWindowEvent: (() => void) | undefined;

onMounted(() => {
  mq.addEventListener("change", applyTheme);
  // Wails hides the window with SW_HIDE, which does not flip the DOM
  // visibilityState; the Go side pushes the real Win32 state once a second.
  offWindowEvent = EventsOn("window:visibility", (visible: boolean) => {
    setWindowVisible(!!visible);
  });
  // The Go self-check only judges the heartbeat while the window is visible,
  // using the same IsWindowVisible probe, so skipping pings while hidden is
  // safe. Ping immediately on show so a long tray session cannot look like a
  // stale heartbeat on the first check after restoring the window.
  offVisibility = watchWindowVisibility(() => {
    if (isWindowVisible()) void Ping().catch(() => {});
  });
  // Heartbeat for the app's health self-check: a visible window that stops
  // beating is a wedged WebView, and the Go side restarts the app instead of
  // leaving a stale page on screen. Hidden windows are throttled by the
  // renderer and are not judged.
  void Ping().catch(() => {});
  heartbeat = window.setInterval(() => {
    if (!isWindowVisible()) return;
    void Ping().catch(() => {});
  }, 5000);
  let gotEvent = false;
  EventsOn("engine:status", (st: { running?: boolean }) => {
    gotEvent = true;
    engRunning.value = !!st.running;
    engBusy.value = false;
  });
  // Fetch initial state in case the engine was already running before the
  // window subscribed (e.g. auto-start or reopening from the tray).
  EngineStatus()
    .then((st) => {
      if (!gotEvent && st) engRunning.value = !!st.running;
    })
    .catch(() => {});
});

onUnmounted(() => {
  mq.removeEventListener("change", applyTheme);
  window.clearInterval(heartbeat);
  offVisibility?.();
  offWindowEvent?.();
});
</script>

<template>
  <div class="app">
    <aside class="sidebar">
      <div class="brand">
        <div class="logo">YS</div>
        <div class="brand-name">YellowSocks</div>
      </div>
      <nav class="nav">
        <button
          v-for="p in pages"
          :key="p.id"
          class="nav-item"
          :class="{ active: current === p.id }"
          @click="current = p.id"
        >
          <span class="nav-icon">
            <svg
              viewBox="0 0 16 16"
              fill="none"
              stroke="currentColor"
              stroke-width="1.1"
              stroke-linecap="round"
              stroke-linejoin="round"
            >
              <path v-for="(d, i) in p.paths" :key="i" :d="d" />
            </svg>
          </span>{{ t(p.key) }}
        </button>
      </nav>
      <div class="sidebar-foot">
        <div class="mini-switch">
          <button
            v-for="th in themes"
            :key="th.id"
            :class="{ active: themeMode === th.id }"
            :title="t(th.key)"
            @click="setTheme(th.id)"
          >
            {{ t(th.key) }}
          </button>
        </div>
      </div>
      <div class="sidebar-toggle-wrap">
        <button
          class="btn sidebar-toggle"
          :class="engRunning ? 'danger' : 'primary'"
          :disabled="engBusy"
          @click="toggleEngine"
        >
          {{ engBusy ? t("engine.working") : engRunning ? t("engine.stop") : t("engine.start") }}
        </button>
      </div>
    </aside>
    <main class="content">
      <KeepAlive>
        <component :is="view" />
      </KeepAlive>
    </main>
  </div>
</template>
