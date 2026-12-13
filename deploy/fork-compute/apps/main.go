// Command apps serves one private site on a dedicated gateway domain.
package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"github.com/coder/coder/v2/coderd/forkcompute"
)

func main() {
	data, err := os.ReadFile(os.Getenv("APP_GATEWAY_CONFIG"))
	var config forkcompute.AppGatewayConfig
	if err != nil || forkcompute.Decode(data, &config) != nil {
		log.Fatal("invalid APP_GATEWAY_CONFIG file")
	}
	h, err := forkcompute.NewAppGateway(config)
	if err != nil {
		log.Fatal(err)
	}
	s := http.Server{Addr: "127.0.0.1:8090", Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	log.Fatal(s.ListenAndServe())
}
