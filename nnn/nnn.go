package main

import (
	"log"
	"net/http"
	"sive.rs/sivers/internal/xx"
)

func main() {
	if err := xx.InitDB(true); err != nil {
		log.Fatalf("InitDB %v", err)
	}
	defer xx.DB.Close()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /random", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "nnn.random")
	})

	mux.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		xx.WebDB(w, r, "nnn.search", q)
	})

	log.Println("NNN @ :2203")
	if err := xx.Unveil("/tmp/.s.PGSQL.5432", "rw"); err != nil {
		log.Fatalf("unveil: %v", err)
	}
	if err := xx.UnveilBlock(); err != nil {
		log.Fatalf("unveil block: %v", err)
	}
	if err := xx.PledgePromises("stdio inet unix"); err != nil {
		log.Fatalf("pledge: %v", err)
	}
	log.Fatal(http.ListenAndServe("127.0.0.1:2203", mux))
}
