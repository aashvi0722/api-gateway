package main

import (
	"fmt"
	"net/http"
)

func startUsersService() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/users", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"status":"ok"}`)
	})
	fmt.Println("Users service running on port 8081")
	http.ListenAndServe(":8081", mux)
}
