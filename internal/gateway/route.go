package gateway

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"github.com/aashvi0722/api-gateway/internal/upstream"
)

type route struct {
	prefix  string
	public  bool
	pool    *upstream.Pool // Nil for the AI API.
	handler http.Handler
}

// sortRoutes puts longer prefixes first, so that the most specific one wins.
func sortRoutes(routes []*route) {
	slices.SortFunc(routes, func(a, b *route) int {
		return cmp.Compare(len(b.prefix), len(a.prefix))
	})
}

// matchRoute matches whole path segments: /users matches /users and /users/7,
// but not /users-admin.
func matchRoute(routes []*route, path string) *route {
	for _, r := range routes {
		if r.prefix == "/" {
			return r
		}
		rest, found := strings.CutPrefix(path, r.prefix)
		if found && (rest == "" || rest[0] == '/') {
			return r
		}
	}
	return nil
}

// hasDotSegment detects attempts to climb out of a route's prefix. The path is
// already percent-decoded, so encoded forms such as %2e%2e%2f are caught too.
func hasDotSegment(path string) bool {
	if !strings.Contains(path, ".") {
		return false
	}
	for segment := range strings.FieldsFuncSeq(path, func(c rune) bool { return c == '/' || c == '\\' }) {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}
