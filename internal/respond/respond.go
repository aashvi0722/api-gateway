// Package respond writes the JSON answers that come from the gateway itself.
package respond

import (
	"encoding/json"
	"net/http"
)

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// Error sends an error in the shape that all gateway errors share.
func Error(w http.ResponseWriter, requestID string, status int, code, message string) {
	JSON(w, status, errorBody{errorDetail{Code: code, Message: message, RequestID: requestID}})
}

// JSON sends body as an answer that must not be cached.
func JSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // Fails only if the client has gone.
}
