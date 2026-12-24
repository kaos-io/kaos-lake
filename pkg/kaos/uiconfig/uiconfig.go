// KAOS (kaos-lake, PRD novelcore/kaos#1283 F-04): new file, Apache-2.0.

// Package uiconfig serves the few KAOS settings the web UI needs: where the KAOS console is, so the
// header can link back to it; where the project's MLflow is, so an app's Model panel can link to it;
// and which repository is the project's legacy one, so it is badged as such rather than as "Other".
package uiconfig

import (
	"encoding/json"
	"net/http"
	"net/url"
)

// Path is where Handler is served.
const Path = "/kaos/v1/ui"

// Handler answers GET /kaos/v1/ui with {"console_url": "...", "mlflow_url": "...",
// "legacy_repository": "...", "meluxina": bool, "storage": bool, "project": "...", "kaos_lib_support": {...}}. None is a secret, so the answer needs no sign-in
// (the header shows before sign-in too). Meluxina says whether this lakeFS serves the MeluXina view
// (/kaos/v1/meluxina), so the UI shows its tab only then; Storage, whether it serves the stored sizes
// (/kaos/v1/storage).
type Handler struct {
	ConsoleURL       string
	MLflowURL        string
	LegacyRepository string
	Meluxina         bool
	Storage          bool
	// Project is this lakeFS's own project (kaos.token_identity.project), so links back to the
	// console open its pages for this project.
	Project string
	// KaosLibSupport is the newest kaos-lib release record (kaos.kaos_lib.support, PRD
	// novelcore/kaos#2017 F-55), served unchanged as kaos_lib_support: the CLI caches the
	// platform's addresses and recommendation from it at login. Opaque on purpose, so a field a
	// newer operator adds passes through. Empty: the field is omitted.
	KaosLibSupport map[string]any
}

// Valid reports whether u is empty (no link) or an absolute http(s) URL.
func Valid(u string) bool {
	if u == "" {
		return true
	}
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "https" || p.Scheme == "http") && p.Host != ""
}

func (h Handler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	link := func(u string) string {
		if !Valid(u) { // never hand the UI a javascript: or other scheme to put in a link
			return ""
		}
		return u
	}
	w.Header().Set("Content-Type", "application/json")
	out := map[string]any{
		"console_url":       link(h.ConsoleURL),
		"mlflow_url":        link(h.MLflowURL),
		"legacy_repository": h.LegacyRepository,
		"meluxina":          h.Meluxina,
		"storage":           h.Storage,
		"project":           h.Project,
	}
	if len(h.KaosLibSupport) > 0 {
		out["kaos_lib_support"] = h.KaosLibSupport
	}
	_ = json.NewEncoder(w).Encode(out)
}
