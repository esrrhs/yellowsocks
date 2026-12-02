// The catalogue lives next to the Go code because the tray renders from it
// too (guiapp/i18n.go embeds the same file). One source, two consumers: a
// label cannot exist in the window and be missing from the menu.
import enRaw from "../../../guiapp/locales/en.json";

// Every user-visible string is one of these keys. t() is typed against it, so
// a typo in a template fails the build instead of rendering the key.
export type MsgKey = keyof typeof enRaw;
type Vars = Record<string, string | number>;

const en: Record<MsgKey, string> = enRaw;

document.documentElement.lang = "en";

// A value may carry two variants separated by "|" (singular|plural), chosen by
// {n}.
function fill(raw: string, vars?: Vars): string {
  let s = raw;
  if (vars && s.includes("|")) {
    const [one, other] = s.split("|");
    s = Number(vars.n) === 1 ? one : (other ?? one);
  }
  if (vars) {
    for (const [k, v] of Object.entries(vars)) {
      s = s.replaceAll(`{${k}}`, String(v));
    }
  }
  return s;
}

// t looks the key up in the catalogue, then falls back to the key itself. The
// fallback is a safety net for a catalogue edited at runtime; with the typed
// key above it should never be exercised.
export function t(key: MsgKey, vars?: Vars): string {
  return fill(en[key] ?? key, vars);
}

// hasKey tells a runtime value (a probe result key, an error code from Go)
// apart from a catalogue key without lying to the type system.
export function hasKey(key: string): key is MsgKey {
  return Object.prototype.hasOwnProperty.call(en, key);
}

// errText renders an error that crossed the binding boundary.
//
// Go reports failures the app words itself as "i18n:" + {"key","vars"} (see
// guiapp/i18n.go) so the banner speaks the user's language; anything else is
// shown verbatim, because a net error or an HTTP status is diagnostic text,
// not a sentence we can translate.
export function errText(e: unknown): string {
  const msg =
    typeof e === "string" ? e : String((e as { message?: string })?.message ?? e ?? "");
  if (!msg.startsWith("i18n:")) return msg;
  try {
    const payload = JSON.parse(msg.slice("i18n:".length)) as {
      key?: string;
      vars?: Record<string, string>;
    };
    if (payload.key && hasKey(payload.key)) {
      return t(payload.key, payload.vars);
    }
  } catch {
    // Malformed payload: fall through and show it as-is rather than nothing.
  }
  return msg;
}
