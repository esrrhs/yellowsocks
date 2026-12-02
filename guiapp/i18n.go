package guiapp

import (
	"embed"
	"encoding/json"
	"strings"
)

// The translation catalogue is shared with the frontend: the same file is
// imported by windows/frontend/src/i18n.ts at build time, so a string can only
// exist in one place and the window and the tray cannot drift apart.
//
//go:embed locales/*.json
var localeFS embed.FS

// The UI ships in English only; the catalogue mechanism stays so strings live
// in one place and the tray and window read the same table.
var supportedLanguages = []string{"en"}

const fallbackLanguage = "en"

var localeTables = mustLoadLocales()

func mustLoadLocales() map[string]map[string]string {
	out := make(map[string]map[string]string, len(supportedLanguages))
	for _, lang := range supportedLanguages {
		data, err := localeFS.ReadFile("locales/" + lang + ".json")
		if err != nil {
			panic("guiapp: read locale " + lang + ": " + err.Error())
		}
		var table map[string]string
		if err := json.Unmarshal(data, &table); err != nil {
			panic("guiapp: parse locale " + lang + ": " + err.Error())
		}
		out[lang] = table
	}
	return out
}

// normalizeLang maps anything the frontend or the settings file may contain
// onto a language the catalogue knows. An unknown value falls back to English,
// which is also what a settings file written before language support existed
// means.
func normalizeLang(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if i := strings.IndexAny(lang, "-_"); i > 0 {
		lang = lang[:i]
	}
	for _, l := range supportedLanguages {
		if l == lang {
			return l
		}
	}
	return fallbackLanguage
}

// tr renders one catalogue entry. Vars are substituted as {name}; a missing
// key or language degrades to the fallback language, then to the key itself,
// so a partial catalogue is never a blank menu item.
func tr(lang, key string, vars map[string]string) string {
	s, ok := localeTables[lang][key]
	if !ok || s == "" {
		s = localeTables[fallbackLanguage][key]
	}
	if s == "" {
		return key
	}
	for k, v := range vars {
		s = strings.ReplaceAll(s, "{"+k+"}", v)
	}
	return s
}

// uiErrorPrefix marks an error whose message is machine readable rather than
// display text: "i18n:" followed by {"key": ..., "vars": {...}}. The window
// detects the prefix and renders the message from the catalogue.
//
// Returning prose from Go would put the same sentence in two places and let
// it drift; Go only knows which message, never how to phrase it.
const uiErrorPrefix = "i18n:"

type uiError struct {
	Key  string            `json:"key"`
	Vars map[string]string `json:"vars,omitempty"`
}

func (e *uiError) Error() string {
	payload, err := json.Marshal(e)
	if err != nil {
		return uiErrorPrefix + `{"key":"err.unknown"}`
	}
	return uiErrorPrefix + string(payload)
}

// uiErr builds a translatable error. The key must exist in the catalogue.
func uiErr(key string, vars map[string]string) error {
	return &uiError{Key: key, Vars: vars}
}
