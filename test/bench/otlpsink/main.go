// Command otlpsink is a counting OTLP/gRPC sink for benchmarks: it accepts
// everything on :4317 and reports totals as JSON on :8080/counts.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/xyz0kRATOS/nex/internal/otlpgrpc/otlptest"
)

func main() {
	srv, err := otlptest.Start(":4317", "")
	if err != nil {
		log.Fatal(err)
	}
	srv.Discard()
	http.HandleFunc("/counts", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(srv.Counts())
	})
	s := &http.Server{Addr: ":8080", ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(s.ListenAndServe())
}
