// Command demo-ai pretends to be an AI provider with an OpenAI-compatible API, so
// that the gateway can be tried without an account and without spending money.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type chatRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Content any `json:"content"`
	} `json:"messages"`
	MaxTokens int  `json:"max_tokens"`
	Stream    bool `json:"stream"`
}

func main() {
	listen := flag.String("listen", ":8084", "address to listen on")
	name := flag.String("name", "demo-ai", "name to use in answers")
	delay := flag.Duration("delay", 30*time.Millisecond, "time to take for each word")
	flag.Parse()
	key := os.Getenv("DEMO_AI_KEY") // Callers must send it, like at a real provider.

	http.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if key != "" && r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, `{"error":{"message":"wrong API key"}}`, http.StatusUnauthorized)
			return
		}
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			http.Error(w, `{"error":{"message":"invalid request"}}`, http.StatusBadRequest)
			return
		}
		question := fmt.Sprint(req.Messages[len(req.Messages)-1].Content)
		words := strings.Fields(fmt.Sprintf("Hello from %s! I am not a real AI, but you asked: %s", *name, question))
		finish := "stop"
		if req.MaxTokens > 0 && len(words) > req.MaxTokens {
			words, finish = words[:req.MaxTokens], "length"
		}
		input := 0
		for _, m := range req.Messages {
			input += len(strings.Fields(fmt.Sprint(m.Content)))
		}
		usage := map[string]int{
			"prompt_tokens": input, "completion_tokens": len(words), "total_tokens": input + len(words),
		}

		base := map[string]any{"id": "chatcmpl-demo", "created": time.Now().Unix(), "model": req.Model}
		if !req.Stream {
			time.Sleep(time.Duration(len(words)) * *delay)
			base["object"], base["usage"] = "chat.completion", usage
			base["choices"] = []any{map[string]any{"index": 0, "finish_reason": finish,
				"message": map[string]string{"role": "assistant", "content": strings.Join(words, " ")}}}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(base)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		base["object"] = "chat.completion.chunk"
		send := func(choices []any, usage any) {
			base["choices"], base["usage"] = choices, usage
			data, _ := json.Marshal(base)
			fmt.Fprintf(w, "data: %s\n\n", data)
			_ = http.NewResponseController(w).Flush()
		}
		for i, word := range words {
			if i > 0 {
				word = " " + word
			}
			send([]any{map[string]any{"index": 0, "delta": map[string]string{"content": word}}}, nil)
			select {
			case <-time.After(*delay):
			case <-r.Context().Done():
				return
			}
		}
		send([]any{map[string]any{"index": 0, "delta": map[string]string{}, "finish_reason": finish}}, nil)
		send([]any{}, usage)
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	log.Printf("%s listening on %s", *name, *listen)
	server := &http.Server{Addr: *listen, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
