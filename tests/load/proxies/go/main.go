// Command proxy is the smallest useful proxy in Go, for the comparison with the one in
// ASP.NET Core next to it. Both read the request, check a token, change the name of the
// model, and pass the answer on. It is no product: it has no limits and no timeouts.
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	upstream, token := os.Getenv("UPSTREAM")+"/v1/chat/completions", "Bearer "+os.Getenv("PROXY_TOKEN")
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2000, DisableCompression: true}}
	http.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body["model"] = json.RawMessage(`"fake-1"`)
		changed, err := json.Marshal(body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		request, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream, bytes.NewReader(changed))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		request.Header.Set("Content-Type", "application/json")
		answer, err := client.Do(request)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = answer.Body.Close() }()
		w.Header().Set("Content-Type", answer.Header.Get("Content-Type"))
		w.WriteHeader(answer.StatusCode)
		flush, buffer := http.NewResponseController(w), make([]byte, 16<<10)
		for {
			n, err := answer.Body.Read(buffer)
			if n > 0 {
				if _, err := w.Write(buffer[:n]); err != nil {
					return
				}
				_ = flush.Flush()
			}
			if err != nil {
				if err != io.EOF {
					panic(http.ErrAbortHandler) // cut the answer, so that the client sees it
				}
				return
			}
		}
	})
	server := &http.Server{Addr: ":8080", ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
