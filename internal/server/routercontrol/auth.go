package routercontrol

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

func authorized(r *http.Request, want string) bool {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	if got == "" || want == "" || strings.ContainsAny(got, "\r\n\x00") {
		return false
	}
	gotHash := sha256.Sum256([]byte(got))
	wantHash := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="cobalt-router-control"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}
