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
	server := &http.Server{Addr: address, Handler: &fakeprovider.Provider{}, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
