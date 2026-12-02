package guiapp

import (
	"encoding/json"
	"strings"
	"testing"
)

// The frontend build already fails when a catalogue is malformed, but the Go
// side renders from the same file (the tray), so it needs its own guard: an
// empty table or a blank value would render as a blank menu item.
func TestLocaleCatalogueLoaded(t *testing.T) {
	en := localeTables["en"]
	if len(en) == 0 {
		t.Fatal("locale table is empty")
	}
	for key, value := range en {
		if value == "" {
			t.Errorf("key %q has an empty value", key)
		}
	}
}

func TestTRFallsBack(t *testing.T) {
	if got := tr("en", "tray.show", nil); got != "Show window" {
		t.Errorf("en tray.show = %q", got)
	}
	if got := tr("en", "tray.conns", map[string]string{"n": "3"}); got != "Connections: 3" {
		t.Errorf("en tray.conns = %q", got)
	}
	// Unknown language: English, not an empty menu item.
	if got := tr("de", "tray.show", nil); got != "Show window" {
		t.Errorf("fallback tray.show = %q", got)
	}
	// Unknown key: the key itself, which is greppable in a bug report.
	if got := tr("en", "no.such.key", nil); got != "no.such.key" {
		t.Errorf("missing key = %q", got)
	}
}

func TestNormalizeLang(t *testing.T) {
	cases := map[string]string{
		"en":      "en",
		"EN":      "en",
		"en-US":   "en",
		"zh-CN":   "en",
		"zh_Hans": "en",
		"":        "en",
		"fr":      "en",
	}
	for in, want := range cases {
		if got := normalizeLang(in); got != want {
			t.Errorf("normalizeLang(%q) = %q, want %q", in, got, want)
		}
	}
}

// A Go-side failure that the app words itself must cross the binding as a
// catalogue key, never as prose: prose is what left the error banner in one
// language while the window showed another.
func TestUIErrorIsMachineReadable(t *testing.T) {
	err := uiErr("err.tunPortChanged", map[string]string{"from": "a:1", "to": "b:2"})
	msg := err.Error()
	if !strings.HasPrefix(msg, uiErrorPrefix) {
		t.Fatalf("message %q does not carry the prefix", msg)
	}
	var payload uiError
	if err := json.Unmarshal([]byte(strings.TrimPrefix(msg, uiErrorPrefix)), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload.Key != "err.tunPortChanged" || payload.Vars["from"] != "a:1" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if _, ok := localeTables["en"][payload.Key]; !ok {
		t.Fatalf("key %q is not in the catalogue", payload.Key)
	}
}
