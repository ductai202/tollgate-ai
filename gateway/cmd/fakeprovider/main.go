// Command fakeprovider runs the scripted provider used in development and tests.
package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/fakeprovider"
)

func main() {
	address := os.Getenv("FAKE_PROVIDER_LISTEN")
	if address == "" {
		address = "127.0.0.1:9090"
	}
	log.Print("fake provider starting")
	provider := &fakeprovider.Provider{}
	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Print("provider call") // the whole-system test compares these with the ledger
		provider.ServeHTTP(w, r)
	})
	server := &http.Server{Addr: address, Handler: counted, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
