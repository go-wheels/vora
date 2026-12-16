package main

import (
	"log"
	"net/http"
	"time"

	"github.com/go-wheels/vora/internal/worker"
)

func main() {
	h, err := worker.New()
	if err != nil {
		log.Fatal(err)
	}
	server := http.Server{Addr: ":9000", Handler: h, ReadTimeout: 30 * time.Second, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
