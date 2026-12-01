package main

import (
	"log"
	"net/http"
	"os"
	"sive.rs/sivers/internal/xx"
)

func main() {
	f, err := os.OpenFile("/tmp/peep.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		log.Printf("warning: couldn't open log file: %v", err)
	} else {
		log.SetOutput(f)
		defer f.Close()
	}

	if err := xx.InitDB(true); err != nil {
		log.Fatalf("InitDB %v", err)
	}
	defer xx.DB.Close()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "peep.loginform")
	})

	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		email := r.FormValue("email")
		pass := r.FormValue("password")
		xx.WebDB(w, r, "peep.login", email, pass)
	})

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "peep.home")
	})

	mux.HandleFunc("GET /next/{cat}", func(w http.ResponseWriter, r *http.Request) {
		kk := xx.OKCookie(r)
		cat := r.PathValue("cat")
		xx.WebDB(w, r, "peep.email_open_next", kk, cat)
	})

	mux.HandleFunc("GET /list/{cat}", func(w http.ResponseWriter, r *http.Request) {
		cat := r.PathValue("cat")
		xx.WebDB(w, r, "peep.emails_unopened", cat)
	})

	mux.HandleFunc("GET /email/{id}", func(w http.ResponseWriter, r *http.Request) {
		kk := xx.OKCookie(r)
		id := r.PathValue("id")
		xx.WebDB(w, r, "peep.email_view", kk, id)
	})

	mux.HandleFunc("GET /vt", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "peep.videotext_list")
	})

	mux.HandleFunc("GET /vt/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		xx.WebDB(w, r, "peep.videotext_one", id)
	})

	mux.HandleFunc("POST /vt/phrase/add/{id1}/{id2}", func(w http.ResponseWriter, r *http.Request) {
		id1 := r.PathValue("id1")
		id2 := r.PathValue("id2")
		xx.WebDB(w, r, "peep.videotext_phrase_add", id1, id2)
	})

	mux.HandleFunc("POST /vt/phrase/del/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		xx.WebDB(w, r, "peep.videotext_phrase_del", id)
	})

	mux.HandleFunc("POST /vt/phrase/upd/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		style := r.FormValue("style")
		word := r.FormValue("word")
		xx.WebDB(w, r, "peep.videotext_phrase_upd", id, style, word)
	})

	log.Println("peep @ :2222")
	log.Fatal(http.ListenAndServe("127.0.0.1:2222", xx.AuthExcept(mux, "/login")))
}
