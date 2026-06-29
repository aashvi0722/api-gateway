package main

import (
	"fmt"
	"net/http"
)

func startOrdersService() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/orders", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	fmt.Println("Orders service running on port 8082")
	http.ListenAndServe(":8082", mux)
}
