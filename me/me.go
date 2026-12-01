package main

// DO LATER: /cal

import (
	"database/sql"
	"encoding/json"
	"log"
	"math/rand"
	"net/http"
	"regexp"
	"strings"

	"sive.rs/sivers/internal/xx"
)

var (
	idRx     = regexp.MustCompile(`^[1-9][0-9]{0,6}$`)
	lopassRx = regexp.MustCompile(`^[a-zA-Z0-9]{4}$`)
)

func main() {
	if err := xx.InitDB(true); err != nil {
		log.Fatalf("InitDB %v", err)
	}
	defer xx.DB.Close()

	// load URIs in advance for "GET /random"
	var allURIs []string
	rows, err := xx.DB.Query("select uri from me.random_uris()")
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			log.Fatal(err)
		}
		allURIs = append(allURIs, uri)
	}
	if err := rows.Err(); err != nil {
		log.Fatalf("me.random_uris: %v", err)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /search", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "me.search", r.URL.Query().Get("q"), r.URL.Query().Get("j"))
	})

	mux.HandleFunc("GET /contact", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "me.contact_form", r.Header.Get("X-Real-IP"))
	})

	mux.HandleFunc("POST /contact", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			xx.Oops(w, err)
			return
		}
		formData := map[string]string{
			"ip":      r.Header.Get("X-Real-IP"),
			"name":    r.PostFormValue("name"),
			"email":   r.PostFormValue("email"),
			"country": r.PostFormValue("country"),
			"city":    r.PostFormValue("city"),
			"state":   r.PostFormValue("state"),
			"sivers":  r.PostFormValue("sivers"),
			"url":     r.PostFormValue("url"),
		}
		jsonData, _ := json.Marshal(formData)
		xx.WebDB(w, r, "me.contact_post", jsonData)
	})

	mux.HandleFunc("GET /comments/{uri}", func(w http.ResponseWriter, r *http.Request) {
		uri := r.PathValue("uri")
		xx.WebDB(w, r, "me.comments", uri)
	})

	mux.HandleFunc("POST /comments/{uri}", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			xx.Oops(w, err)
			return
		}
		formData := map[string]string{
			"uri":     r.PathValue("uri"),
			"name":    r.PostFormValue("name"),
			"email":   r.PostFormValue("email"),
			"comment": r.PostFormValue("comment"),
			"ip":      r.Header.Get("X-Real-IP"),
		}
		jsonData, _ := json.Marshal(formData)
		xx.WebDB(w, r, "me.comment_post", jsonData)
	})

	mux.HandleFunc("GET /list", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/contact", 307)
	})

	mux.HandleFunc("GET /list/{id}/{lopass}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		lopass := r.PathValue("lopass")
		if idRx.MatchString(id) && lopassRx.MatchString(lopass) {
			xx.WebDB(w, r, "me.list_form", id, lopass)
		} else {
			http.Redirect(w, r, "/contact", 307)
		}
	})

	mux.HandleFunc("POST /list/{id}/{lopass}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		lopass := r.PathValue("lopass")
		listype := r.PostFormValue("listype")
		if idRx.MatchString(id) &&
			lopassRx.MatchString(lopass) &&
			// TODO: check for List-Unsubscribe=One-Click
			// TODO: then it's RFC 8058 — Signaling One-Click Functionality for List Email Headers
			// treat as "none" then return HTTP 204
			(listype == "all" || listype == "some" || listype == "none") {
			xx.WebDB(w, r, "me.list_post", id, lopass, listype)
		} else {
			http.Redirect(w, r, "/contact", 307)
		}
	})

	mux.HandleFunc("GET /random", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/"+allURIs[rand.Intn(len(allURIs))], 307)
	})

	mux.HandleFunc("GET /meet1", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "me.meet1", r.URL.Query().Get("t"))
	})

	mux.HandleFunc("POST /meet1/del", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "me.meet1del", r.PostFormValue("t"))
	})

	mux.HandleFunc("POST /meet1", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "me.meet1set", r.PostFormValue("t"), r.PostFormValue("a"))
	})

////////////////store START

	mux.HandleFunc("GET /store", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "st0re.home", xx.Cookie(r, "country"), xx.Cookie(r, "currency"), xx.Cookie(r, "cart"))
	})

////////////////store END

	log.Println("sive.rs @ :2209")
	if err := xx.Unveil("/tmp/.s.PGSQL.5432", "rw"); err != nil {
		log.Fatalf("unveil: %v", err)
	}
	if err := xx.UnveilBlock(); err != nil {
		log.Fatalf("unveil block: %v", err)
	}
	if err := xx.PledgePromises("stdio inet unix"); err != nil {
		log.Fatalf("pledge: %v", err)
	}
	log.Fatal(http.ListenAndServe("127.0.0.1:2209", storeFirst(mux)))
}

////////////////store INTERCEPT
func storeFirst(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/store") {
			next.ServeHTTP(w, r)
			return
		}
		var head sql.NullString
		err := xx.DB.QueryRowContext(r.Context(),
			"select head from st0re.valid8($1, $2, $3, $4)",
			xx.Cookie(r, "country"),
			xx.Cookie(r, "currency"),
			xx.Cookie(r, "cart"),
			r.Header.Get("X-Real-IP")).Scan(&head)
		if err != nil {
			xx.Oops(w, err)
			return
		}
		if head.Valid {
			xx.SetHead(w, r, head.String)
		}

		next.ServeHTTP(w, r)
	})
}
