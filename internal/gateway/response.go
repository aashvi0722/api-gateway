package gateway

import (
	"net/http"

	"github.com/aashvi0722/api-gateway/internal/respond"
)

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	respond.Error(w, infoFrom(r).id, status, code, message)
}

func writeStatus(w http.ResponseWriter, status int, value string) {
	respond.JSON(w, status, map[string]string{"status": value})
}
