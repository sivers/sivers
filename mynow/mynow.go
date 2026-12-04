package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/chai2010/webp"
	"sive.rs/sivers/internal/xx"
)

const (
	webpDir        = "/var/www/html/nownownow.com/m/"
	maxUploadBytes = 5 << 20
	maxImageDim    = 4000
	maxImagePixels = maxImageDim * maxImageDim
	maxCDNQueue    = 16
)

var errImageTooLarge = errors.New("image dimensions too large")

func validCode(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
			return false
		}
	}
	return true
}

func decodePhoto(r io.ReadSeeker) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(r)
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageDim || cfg.Height > maxImageDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return nil, errImageTooLarge
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(r)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 ||
		b.Dx() > maxImageDim || b.Dy() > maxImageDim ||
		int64(b.Dx())*int64(b.Dy()) > maxImagePixels {
		return nil, errImageTooLarge
	}
	return img, nil
}

// writeFileAtomic writes via O_WRONLY|O_CREATE|O_EXCL (mode 0644) and renames
// into place so it works under OpenBSD unveil("rwc") and pledge without fattr.
func writeFileAtomic(dir, filename string, data []byte) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, "."+filename+"."+hex.EncodeToString(rnd[:])+".tmp")
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		os.Remove(tmpPath)
		return writeErr
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return closeErr
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, filename)); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

type cdnUploader struct {
	uploadBase string
	purgeBase  string
	pass       string
	apiKey     string
	client     *http.Client

	mu      sync.Mutex
	pending map[string][]byte
	order   []string
	notify  chan struct{}
	maxJobs int
}

func newCDNUploader(host, pass, apiKey string, maxJobs int) *cdnUploader {
	var uploadBase string
	if host != "" {
		uploadBase = "https://" + host + "/now3/"
	}
	u := &cdnUploader{
		uploadBase: uploadBase,
		purgeBase:  "https://api.bunny.net/purge?url=https%3A%2F%2Fm.nownownow.com%2F",
		pass:       pass,
		apiKey:     apiKey,
		client:     &http.Client{Timeout: 30 * time.Second},
		pending:    make(map[string][]byte),
		notify:     make(chan struct{}, 1),
		maxJobs:    maxJobs,
	}
	go u.run()
	return u
}

func (u *cdnUploader) enqueue(filename string, data []byte) {
	if u.uploadBase == "" {
		return
	}
	u.mu.Lock()
	if _, exists := u.pending[filename]; exists {
		u.pending[filename] = data
	} else if len(u.order) >= u.maxJobs {
		u.mu.Unlock()
		log.Printf("CDN upload queue full; dropping %s", filename)
		return
	} else {
		u.pending[filename] = data
		u.order = append(u.order, filename)
	}
	u.mu.Unlock()

	select {
	case u.notify <- struct{}{}:
	default:
	}
}

func (u *cdnUploader) run() {
	for range u.notify {
		for {
			u.mu.Lock()
			if len(u.order) == 0 {
				u.mu.Unlock()
				break
			}
			filename := u.order[0]
			u.order[0] = ""
			u.order = u.order[1:]
			if len(u.order) == 0 {
				u.order = nil
			}
			data := u.pending[filename]
			delete(u.pending, filename)
			u.mu.Unlock()

			u.upload(filename, data)
		}
	}
}

func (u *cdnUploader) upload(filename string, data []byte) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("panic in CDN upload: %v", r)
		}
	}()
	if u.uploadBase == "" {
		return
	}

	req, err := http.NewRequest(http.MethodPut, u.uploadBase+filename, bytes.NewReader(data))
	if err != nil {
		log.Printf("ERROR creating PUT: %v\n", err)
		return
	}
	req.Header.Set("AccessKey", u.pass)
	req.Header.Set("Content-Type", "image/webp")
	resp, err := u.client.Do(req)
	if err != nil {
		log.Printf("ERROR sending PUT: %v\n", err)
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("CDN upload failed for %s: status %d", filename, resp.StatusCode)
		return
	}

	req, err = http.NewRequest(http.MethodPost, u.purgeBase+filename, nil)
	if err != nil {
		log.Printf("ERROR creating POST: %v\n", err)
		return
	}
	req.Header.Set("AccessKey", u.apiKey)
	resp, err = u.client.Do(req)
	if err != nil {
		log.Printf("ERROR sending POST: %v\n", err)
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("CDN purge failed for %s: status %d", filename, resp.StatusCode)
	}
}

func handlePhotoUpload(
	dir string,
	lookupPublicID func(ctx context.Context, cookie string) (sql.NullString, error),
	markPhotoSet func(ctx context.Context, cookie string) error,
	cdn *cdnUploader,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie := xx.OKCookie(r)
		if cookie == "" {
			http.Redirect(w, r, "/f", http.StatusSeeOther)
			return
		}

		// authenticate and get code for naming webp file before touching r.Body
		code, err := lookupPublicID(r.Context(), cookie)
		if err != nil {
			xx.Oops(w, err)
			return
		}
		if !code.Valid {
			http.Redirect(w, r, "/f", http.StatusSeeOther)
			return
		}
		if !validCode(code.String) {
			xx.Oops(w, fmt.Errorf("invalid public_id: %q", code.String))
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
		if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				http.Error(w, "photo too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Redirect(w, r, "/photo", http.StatusSeeOther)
			return
		}
		defer r.MultipartForm.RemoveAll()

		file, _, err := r.FormFile("photo")
		if err != nil {
			http.Redirect(w, r, "/photo", http.StatusSeeOther)
			return
		}
		defer file.Close()

		img, err := decodePhoto(file)
		if err != nil {
			if errors.Is(err, errImageTooLarge) {
				http.Error(w, "image dimensions too large", http.StatusBadRequest)
				return
			}
			http.Redirect(w, r, "/photo", http.StatusSeeOther)
			return
		}

		// convert their uploaded image to webp format
		var buf bytes.Buffer
		if err := webp.Encode(&buf, img, &webp.Options{
			Lossless: false,
			Quality:  90,
		}); err != nil {
			xx.Oops(w, err)
			return
		}

		filename := code.String + ".webp"
		if err := writeFileAtomic(dir, filename, buf.Bytes()); err != nil {
			xx.Oops(w, err)
			return
		}

		// update DB to say the photo is now saved
		if err := markPhotoSet(r.Context(), cookie); err != nil {
			xx.Oops(w, err)
			return
		}

		if cdn != nil {
			cdn.enqueue(filename, buf.Bytes())
		}

		http.Redirect(w, r, "/photo", http.StatusSeeOther)
	}
}

func main() {
	if err := xx.InitDB(true); err != nil {
		log.Fatalf("InitDB %v", err)
	}
	defer xx.DB.Close()

	var (
		CDNHOST string
		CDNPASS string
		CDNAPIK string
	)
	_ = xx.DB.QueryRow("select o.config('cdn-nnn-host')").Scan(&CDNHOST)
	_ = xx.DB.QueryRow("select o.config('cdn-nnn-pass')").Scan(&CDNPASS)
	_ = xx.DB.QueryRow("select o.config('cdn-api-key')").Scan(&CDNAPIK)
	cdn := newCDNUploader(CDNHOST, CDNPASS, CDNAPIK, maxCDNQueue)

	mux := http.NewServeMux()

	mux.HandleFunc("GET /f", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.authform", xx.OKCookie(r), r.URL.Query().Get("m"))
	})

	mux.HandleFunc("POST /f", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.authpost", xx.OKCookie(r), r.FormValue("email"))
	})

	mux.HandleFunc("GET /e", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.welcome", xx.OKCookie(r), r.URL.Query().Get("t"))
	})

	mux.HandleFunc("POST /e", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.login", r.FormValue("t"), r.FormValue("i"))
	})

	mux.HandleFunc("GET /z", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.logout", xx.OKCookie(r))
	})

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.whereru", xx.OKCookie(r))
	})

	mux.HandleFunc("POST /where", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.whereset", xx.OKCookie(r), r.FormValue("city"), r.FormValue("state"), r.FormValue("country"))
	})

	mux.HandleFunc("GET /urls", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.urls", xx.OKCookie(r))
	})

	mux.HandleFunc("POST /urls", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.urladd", xx.OKCookie(r), r.FormValue("url"))
	})

	mux.HandleFunc("POST /url/{id}/main", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.urlmain", xx.OKCookie(r), r.PathValue("id"))
	})

	mux.HandleFunc("POST /url/{id}/delete", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.urldel", xx.OKCookie(r), r.PathValue("id"))
	})

	mux.HandleFunc("GET /photo", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.photo", xx.OKCookie(r))
	})

	mux.HandleFunc("GET /profile", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.profile", xx.OKCookie(r), r.URL.Query().Get("edit1"))
	})

	mux.HandleFunc("POST /profile", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.profileset", xx.OKCookie(r), r.FormValue("qcode"), r.FormValue("answer"))
	})

	mux.HandleFunc("POST /check/{id}/{action}", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.checkdone", xx.OKCookie(r), r.PathValue("id"), r.PathValue("action"))
	})

	mux.HandleFunc("POST /check/{id}", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.checkupdate", xx.OKCookie(r), r.PathValue("id"), r.FormValue("look4"), r.FormValue("updated_at"))
	})

	mux.HandleFunc("GET /check/{id}", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.checkone", xx.OKCookie(r), r.PathValue("id"))
	})

	mux.HandleFunc("GET /check", func(w http.ResponseWriter, r *http.Request) {
		xx.WebDB(w, r, "mynow.checknext", xx.OKCookie(r))
	})

	// PHOTO UPLOAD
	mux.HandleFunc("POST /photo", handlePhotoUpload(
		webpDir,
		func(ctx context.Context, cookie string) (sql.NullString, error) {
			var code sql.NullString
			err := xx.DB.QueryRowContext(ctx, "select mynow.publicid($1)", cookie).Scan(&code)
			return code, err
		},
		func(ctx context.Context, cookie string) error {
			_, err := xx.DB.ExecContext(ctx, "select mynow.photoset($1)", cookie)
			return err
		},
		cdn,
	))

	log.Println("MyNow @ :2206")
	for _, u := range [][2]string{
		{"/tmp/.s.PGSQL.5432", "rw"},
		{webpDir, "rwc"},
		{"/etc/resolv.conf", "r"},
		{"/etc/hosts", "r"},
		{"/etc/ssl/cert.pem", "r"},
	} {
		if err := xx.Unveil(u[0], u[1]); err != nil {
			log.Fatalf("unveil %s: %v", u[0], err)
		}
	}
	if err := xx.UnveilBlock(); err != nil {
		log.Fatalf("unveil block: %v", err)
	}
	if err := xx.PledgePromises("stdio inet dns unix rpath wpath cpath"); err != nil {
		log.Fatalf("pledge: %v", err)
	}
	log.Fatal(http.ListenAndServe("127.0.0.1:2206", xx.AuthExcept(mux, "/f", "/e", "/z")))
}
