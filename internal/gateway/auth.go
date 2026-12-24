package gateway

import (
	"net/http"
	"strings"

	"github.com/aashvi0722/api-gateway/internal/apikey"
	"github.com/aashvi0722/api-gateway/internal/clientip"
)

const (
	apiKeyHeader = "X-API-Key"
	// clientHeader tells backends which API key's owner is calling.
	clientHeader = "X-Gateway-Client"
)

// admit checks the API key, its permissions and the rate limit. It answers the
// request itself when it returns false.
func (g *Gateway) admit(w http.ResponseWriter, r *http.Request, route *route) bool {
	info := infoFrom(r)
	address := "ip:" + clientip.Key(info.client)
	if route.public {
		return g.allow(w, r, address, g.defaultLimit)
	}

	secret := presentedKey(r.Header)
	key, valid := g.keys.Authenticate(secret)
	if !valid {
		// Failed attempts count against the address, which slows down guessing.
		if !g.allow(w, r, address, g.defaultLimit) {
			return false
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		if secret == "" {
			writeError(w, r, http.StatusUnauthorized, "missing_api_key", "An API key is required.")
		} else {
			writeError(w, r, http.StatusUnauthorized, "invalid_api_key", "The API key is not valid.")
		}
		return false
	}

	info.key = key
	limit := g.defaultLimit
	if key.RateLimit != nil {
		limit = *key.RateLimit
	}
	if !g.allow(w, r, "key:"+key.ID, limit) {
		return false
	}
	if !key.CanAccess(route.prefix) {
		writeError(w, r, http.StatusForbidden, "route_forbidden", "This API key cannot use this route.")
		return false
	}
	return true
}

// presentedKey reads the key from X-API-Key or from "Authorization: Bearer".
// Keys in the URL are not supported, because URLs end up in logs.
func presentedKey(h http.Header) string {
	if key := h.Get(apiKeyHeader); key != "" {
		return key
	}
	return bearerKey(h.Get("Authorization"))
}

// bearerKey returns "" for bearer tokens that are not gateway keys, since those
// are meant for the backend.
func bearerKey(authorization string) string {
	scheme, token, _ := strings.Cut(authorization, " ")
	token = strings.TrimSpace(token)
	if strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, apikey.Prefix) {
		return token
	}
	return ""
}

// removeAPIKey keeps the caller's key from reaching the backend. An
// Authorization header meant for the backend is left alone.
func removeAPIKey(h http.Header) {
	h.Del(apiKeyHeader)
	for _, value := range h.Values("Authorization") {
		if bearerKey(value) != "" {
			h.Del("Authorization")
			return
		}
	}
}
