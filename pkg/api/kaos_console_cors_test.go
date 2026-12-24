// KAOS (kaos-lake, PRD novelcore/kaos#2777 F-25, F-26): new file, Apache-2.0.

package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/treeverse/lakefs/pkg/kaos/storagesize"
)

// The routes the KAOS console reads from the browser, as serve.go registers them: each answers its
// preflight and grants the configured origin, and the MeluXina snapshot post does not.
func TestKAOSConsoleReadsFromTheBrowser(t *testing.T) {
	const console = "https://kaos-io.console.example.org"
	viper.Set("kaos.ui.cors_origins", []string{console})
	storagesize.SetActive(&storagesize.Service{})
	t.Cleanup(func() {
		viper.Set("kaos.ui.cors_origins", []string{})
		storagesize.SetActive(nil)
	})
	handler, _ := setupHandler(t)

	call := func(method, path, requested string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Origin", console)
		if requested != "" {
			r.Header.Set("Access-Control-Request-Method", requested)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}
	// /kaos/v1/meluxina is not registered here (no workload identity): the grant still covers the path.
	for _, path := range []string{"/kaos/v1/meluxina", "/kaos/v1/ui", "/kaos/v1/storage"} {
		pre := call(http.MethodOptions, path, http.MethodGet)
		require.Equal(t, http.StatusNoContent, pre.Code, path)
		require.Equal(t, console, pre.Header().Get("Access-Control-Allow-Origin"), path)
		require.Equal(t, console, call(http.MethodGet, path, "").Header().Get("Access-Control-Allow-Origin"), path)
	}
	require.Equal(t, http.StatusForbidden, call(http.MethodOptions, "/kaos/v1/storage", http.MethodPost).Code)
	require.Empty(t, call(http.MethodPost, "/kaos/v1/meluxina/snapshot", "").Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, http.StatusUnauthorized, call(http.MethodGet, "/kaos/v1/storage", "").Code, "sign-in required")

	var ui map[string]any
	require.NoError(t, json.Unmarshal(call(http.MethodGet, "/kaos/v1/ui", "").Body.Bytes(), &ui))
	require.Equal(t, true, ui["storage"])
	require.Equal(t, false, ui["meluxina"])
}
