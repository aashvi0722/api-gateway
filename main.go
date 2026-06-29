package main

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"context"
	"time"
)

func main() {
	config, err := loadConfig("routes.yaml")
	if err != nil {
		fmt.Println("Error loading config:", err)
		return
	}
	fmt.Println("Routes loaded:", len(config.Routes))
    r1 := NewRedisRateLimiter(10, 2)
	for _, route := range config.Routes {
    target, _ := url.Parse(route.Target)
    proxy := httputil.NewSingleHostReverseProxy(target)
    cb := NewCircuitBreaker(3, 10*time.Second)

    http.HandleFunc(route.Prefix, func(w http.ResponseWriter, r *http.Request) {
        if !cb.Allow() {
            http.Error(w, "Service Unavailable", 503)
            return
        }
        userID := r.Header.Get("X-User-ID")
        if !r1.Allow(context.Background(), userID) {
            http.Error(w, "Too Many Requests", 429)
            return
        }
        proxy.ServeHTTP(w, r)
        cb.RecordSuccess()
         })
            
		
	}


	go startUsersService()
	go startOrdersService()
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	fmt.Println("gateway running on port 8080")
	http.ListenAndServe(":8080", nil)

}
