package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chai2010/webp"
	"sive.rs/sivers/internal/xx"
)

const testCookie = "0123456789abcdef0123456789abcdef"

type failOnReadBody struct {
	readCalled bool
}

func (b *failOnReadBody) Read([]byte) (int, error) {
	b.readCalled = true
	return 0, io.EOF
}

func (b *failOnReadBody) Close() error { return nil }

func makeMultipartPhoto(t *testing.T, fieldName string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile(fieldName, "pic.png")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return &body, mw.FormDataContentType()
}

func makeSmallPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// makePNGBombHeader builds a minimal valid PNG header claiming huge width x height
// so image.DecodeConfig parses the dimensions without any real pixel data.
func makePNGBombHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	binary.Write(&buf, binary.BigEndian, uint32(len(ihdr)))
	buf.WriteString("IHDR")
	buf.Write(ihdr[:])
	crc := crc32.NewIEEE()
	crc.Write([]byte("IHDR"))
	crc.Write(ihdr[:])
	binary.Write(&buf, binary.BigEndian, crc.Sum32())
	return buf.Bytes()
}

func TestValidCode(t *testing.T) {
	valid := []string{"Ab12", "0000", "zzzz", "ZZZZ"}
	for _, s := range valid {
		if !validCode(s) {
			t.Errorf("validCode(%q) = false, want true", s)
		}
	}
	invalid := []string{"", "abc", "abcde", "../a", "ab/c", "ab.c", "ab c", "ab_c", "ab-c"}
	for _, s := range invalid {
		if validCode(s) {
			t.Errorf("validCode(%q) = true, want false", s)
		}
	}
}

func TestUnauthenticatedDoesNotReadBody(t *testing.T) {
	dir := t.TempDir()
	h := handlePhotoUpload(
		dir,
		func(ctx context.Context, cookie string) (sql.NullString, error) {
			return sql.NullString{Valid: false}, nil
		},
		func(ctx context.Context, cookie string) error {
			t.Fatal("markPhotoSet should not be called")
			return nil
		},
		nil,
	)

	body := &failOnReadBody{}
	req := httptest.NewRequest(http.MethodPost, "/photo", body)
	req.AddCookie(&http.Cookie{Name: "ok", Value: testCookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/f" {
		t.Fatalf("got status %d location %q, want 303 /f", rec.Code, rec.Header().Get("Location"))
	}
	if body.readCalled {
		t.Fatal("request body was read before authentication succeeded")
	}
}

func TestInvalidCodeRejected(t *testing.T) {
	dir := t.TempDir()
	h := handlePhotoUpload(
		dir,
		func(ctx context.Context, cookie string) (sql.NullString, error) {
			return sql.NullString{String: "../x", Valid: true}, nil
		},
		func(ctx context.Context, cookie string) error {
			t.Fatal("markPhotoSet should not be called")
			return nil
		},
		nil,
	)

	body := &failOnReadBody{}
	req := httptest.NewRequest(http.MethodPost, "/photo", body)
	req.AddCookie(&http.Cookie{Name: "ok", Value: testCookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("got status %d, want 500", rec.Code)
	}
	if body.readCalled {
		t.Fatal("request body was read despite invalid public_id")
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	dir := t.TempDir()
	h := handlePhotoUpload(
		dir,
		func(ctx context.Context, cookie string) (sql.NullString, error) {
			return sql.NullString{String: "Ab12", Valid: true}, nil
		},
		func(ctx context.Context, cookie string) error {
			t.Fatal("markPhotoSet should not be called")
			return nil
		},
		nil,
	)

	oversized := bytes.Repeat([]byte("A"), maxUploadBytes+1024)
	body, ct := makeMultipartPhoto(t, "photo", oversized)
	req := httptest.NewRequest(http.MethodPost, "/photo", body)
	req.Header.Set("Content-Type", ct)
	req.AddCookie(&http.Cookie{Name: "ok", Value: testCookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got status %d, want 413", rec.Code)
	}
}

func TestDecompressionBombRejected(t *testing.T) {
	dir := t.TempDir()
	h := handlePhotoUpload(
		dir,
		func(ctx context.Context, cookie string) (sql.NullString, error) {
			return sql.NullString{String: "Ab12", Valid: true}, nil
		},
		func(ctx context.Context, cookie string) error {
			t.Fatal("markPhotoSet should not be called")
			return nil
		},
		nil,
	)

	bomb := makePNGBombHeader(50000, 50000)
	body, ct := makeMultipartPhoto(t, "photo", bomb)
	req := httptest.NewRequest(http.MethodPost, "/photo", body)
	req.Header.Set("Content-Type", ct)
	req.AddCookie(&http.Cookie{Name: "ok", Value: testCookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400", rec.Code)
	}
}

func TestValidPhotoUploadAndCDN(t *testing.T) {
	dir := t.TempDir()

	var (
		mu       sync.Mutex
		putPath  string
		putKey   string
		putCT    string
		putBody  []byte
		purgeURL string
		purgeKey string
		done     = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			putPath = r.URL.Path
			putKey = r.Header.Get("AccessKey")
			putCT = r.Header.Get("Content-Type")
			putBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case http.MethodPost:
			purgeURL = r.URL.RequestURI()
			purgeKey = r.Header.Get("AccessKey")
			w.WriteHeader(http.StatusOK)
			select {
			case <-done:
			default:
				close(done)
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	cdn := &cdnUploader{
		uploadBase: srv.URL + "/now3/",
		purgeBase:  srv.URL + "/purge?url=https%3A%2F%2Fm.nownownow.com%2F",
		pass:       "secret-pass",
		apiKey:     "secret-api",
		client:     srv.Client(),
		pending:    make(map[string][]byte),
		notify:     make(chan struct{}, 1),
		maxJobs:    maxCDNQueue,
	}
	go cdn.run()

	photoSetCalled := false
	h := handlePhotoUpload(
		dir,
		func(ctx context.Context, cookie string) (sql.NullString, error) {
			if cookie != testCookie {
				t.Errorf("unexpected cookie %q", cookie)
			}
			return sql.NullString{String: "Ab12", Valid: true}, nil
		},
		func(ctx context.Context, cookie string) error {
			photoSetCalled = true
			return nil
		},
		cdn,
	)

	pngBytes := makeSmallPNG(t, 16, 12, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	body, ct := makeMultipartPhoto(t, "photo", pngBytes)
	req := httptest.NewRequest(http.MethodPost, "/photo", body)
	req.Header.Set("Content-Type", ct)
	req.AddCookie(&http.Cookie{Name: "ok", Value: testCookie})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/photo" {
		t.Fatalf("got status %d location %q, want 303 /photo", rec.Code, rec.Header().Get("Location"))
	}
	if !photoSetCalled {
		t.Fatal("markPhotoSet was not called")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "Ab12.webp" {
		t.Fatalf("unexpected files in dir: %v", entries)
	}

	diskBytes, err := os.ReadFile(filepath.Join(dir, "Ab12.webp"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	decoded, err := webp.Decode(bytes.NewReader(diskBytes))
	if err != nil {
		t.Fatalf("webp.Decode: %v", err)
	}
	if decoded.Bounds().Dx() != 16 || decoded.Bounds().Dy() != 12 {
		t.Fatalf("decoded bounds %v, want 16x12", decoded.Bounds())
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for CDN upload + purge")
	}

	mu.Lock()
	defer mu.Unlock()
	if putPath != "/now3/Ab12.webp" || putKey != "secret-pass" || putCT != "image/webp" {
		t.Fatalf("unexpected PUT: path=%q key=%q ct=%q", putPath, putKey, putCT)
	}
	if !bytes.Equal(putBody, diskBytes) {
		t.Fatal("CDN PUT body does not match disk file")
	}
	if !strings.HasSuffix(purgeURL, "Ab12.webp") || purgeKey != "secret-api" {
		t.Fatalf("unexpected purge: url=%q key=%q", purgeURL, purgeKey)
	}
}

func TestCDNUploaderCoalescesAndSerializes(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

	var (
		mu      sync.Mutex
		uploads []string
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			val := string(b)
			mu.Lock()
			uploads = append(uploads, val)
			n := len(uploads)
			mu.Unlock()
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		mu.Lock()
		n := len(uploads)
		mu.Unlock()
		if n == 2 {
			select {
			case <-done:
			default:
				close(done)
			}
		}
	}))
	defer srv.Close()

	cdn := &cdnUploader{
		uploadBase: srv.URL + "/now3/",
		purgeBase:  srv.URL + "/purge?url=",
		client:     srv.Client(),
		pending:    make(map[string][]byte),
		notify:     make(chan struct{}, 1),
		maxJobs:    4,
	}
	go cdn.run()

	cdn.enqueue("Ab12.webp", []byte("v1"))
	<-firstStarted

	// While v1 is in flight, enqueue v2, v3, v4 for the same file:
	// they must coalesce so only v4 is uploaded after v1 completes.
	cdn.enqueue("Ab12.webp", []byte("v2"))
	cdn.enqueue("Ab12.webp", []byte("v3"))
	cdn.enqueue("Ab12.webp", []byte("v4"))
	close(releaseFirst)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for coalesced upload")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(uploads) != 2 || uploads[0] != "v1" || uploads[1] != "v4" {
		t.Fatalf("got uploads %v, want [v1 v4]", uploads)
	}
}

func TestWriteFileAtomicUnderOpenBSDSandbox(t *testing.T) {
	if runtime.GOOS != "openbsd" {
		t.Skip("OpenBSD-specific unveil/pledge test")
	}
	if dir := os.Getenv("TEST_SANDBOX_DIR"); dir != "" {
		if err := xx.Unveil(dir, "rwc"); err != nil {
			t.Fatalf("unveil: %v", err)
		}
		if err := xx.UnveilBlock(); err != nil {
			t.Fatalf("unveil block: %v", err)
		}
		if err := xx.PledgePromises("stdio inet dns unix rpath wpath cpath"); err != nil {
			t.Fatalf("pledge: %v", err)
		}
		if err := writeFileAtomic(dir, "Ab12.webp", []byte("hello-webp")); err != nil {
			t.Fatalf("writeFileAtomic under sandbox: %v", err)
		}
		return
	}

	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWriteFileAtomicUnderOpenBSDSandbox$")
	cmd.Env = append(os.Environ(), "TEST_SANDBOX_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandbox subprocess failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "Ab12.webp"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "hello-webp" {
		t.Fatalf("got %q, want %q", got, "hello-webp")
	}
	info, err := os.Stat(filepath.Join(dir, "Ab12.webp"))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm()&0004 == 0 {
		t.Fatalf("file mode %o is not world-readable for nginx", info.Mode().Perm())
	}
}
