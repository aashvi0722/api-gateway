// Command demo-backend is a tiny service for trying out the gateway.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"time"
)

func main() {
	listen := flag.String("listen", ":8081", "address to listen on")
	name := flag.String("name", "users", "service name to report")
	flag.Parse()

	server := &http.Server{
		Addr:              *listen,
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"service": *name,
				"method":  r.Method,
				"path":    r.URL.Path,
			})
		}),
	}
	log.Printf("%s service listening on %s", *name, *listen)
	log.Fatal(server.ListenAndServe())
}
