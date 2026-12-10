package camera

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexeevp/observer-dvr/internal/config"
)

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func readAll(t *testing.T, m *mjpegReader, n int) [][]byte {
	t.Helper()
	var out [][]byte
	for len(out) < n {
		f, err := m.next(func() bool { return true })
		if err != nil {
			t.Fatalf("frame %d: %v", len(out), err)
		}
		out = append(out, f)
	}
	return out
}

func TestMJPEGReaderContentLength(t *testing.T) {
	a, b := []byte("\xff\xd8first\r\n--x\r\n\xff\xd9"), []byte("\xff\xd8second\xff\xd9")
	stream := fmt.Sprintf("--x\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n%s\r\n"+
		"--x\r\ncontent-length: %d\r\n\r\n%s\r\n", len(a), a, len(b), b)
	frames := readAll(t, newMJPEGReader(strings.NewReader(stream), "x"), 2)
	if !bytes.Equal(frames[0], a) || !bytes.Equal(frames[1], b) {
		t.Fatalf("got %q", frames)
	}
}

// Without Content-Length a part ends at the next boundary line. Boundaries
// declared with leading dashes and a preamble are tolerated.
func TestMJPEGReaderBoundaryOnly(t *testing.T) {
	stream := "preamble\r\n----myboundary\r\nContent-Type: image/jpeg\r\n\r\n\xff\xd8one\nline\xff\xd9\r\n" +
		"----myboundary\r\n\r\n\xff\xd8two\xff\xd9\r\n----myboundary\r\n"
	frames := readAll(t, newMJPEGReader(strings.NewReader(stream), "--myboundary"), 2)
	if string(frames[0]) != "\xff\xd8one\nline\xff\xd9" || string(frames[1]) != "\xff\xd8two\xff\xd9" {
		t.Fatalf("got %q", frames)
	}
}

// Frames that are not wanted are skipped, and the stream stays in sync.
func TestMJPEGReaderSkips(t *testing.T) {
	var sb strings.Builder
	for i := range 5 {
		f := fmt.Sprintf("\xff\xd8frame%d\xff\xd9", i)
		fmt.Fprintf(&sb, "--b\r\nContent-Length: %d\r\n\r\n%s\r\n", len(f), f)
	}
	for i := range 5 {
		f := fmt.Sprintf("\xff\xd8nolen%d\xff\xd9", i)
		fmt.Fprintf(&sb, "--b\r\n\r\n%s\r\n", f)
	}
	sb.WriteString("--b\r\n")
	m := newMJPEGReader(strings.NewReader(sb.String()), "b")
	var got []string
	for i := range 10 {
		f, err := m.next(func() bool { return i%2 == 0 })
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if (f != nil) != (i%2 == 0) {
			t.Fatalf("frame %d: got %q", i, f)
		}
		if f != nil {
			got = append(got, string(f))
		}
	}
	want := []string{"\xff\xd8frame0\xff\xd9", "\xff\xd8frame2\xff\xd9", "\xff\xd8frame4\xff\xd9",
		"\xff\xd8nolen1\xff\xd9", "\xff\xd8nolen3\xff\xd9"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMJPEGReaderErrors(t *testing.T) {
	cases := map[string]string{
		"closed":    "--b\r\nContent-Length: 100\r\n\r\nshort",
		"bad len":   "--b\r\nContent-Length: -5\r\n\r\n",
		"huge len":  fmt.Sprintf("--b\r\nContent-Length: %d\r\n\r\n", maxMJPEGFrame+1),
		"no stream": strings.Repeat("<html>not a stream</html>\n", maxMJPEGFrame/20),
	}
	for name, stream := range cases {
		if _, err := newMJPEGReader(strings.NewReader(stream), "b").next(func() bool { return true }); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func testWorker(url string) *worker {
	m := &Manager{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w := &worker{m: m, restart: make(chan struct{}, 1), network: true}
	w.rec.w = w
	cs := config.DefaultCamera("phone")
	cs.FPS = 5
	cs.Paused = true // only the live view: no records directory needed
	cs.URL, cs.User, cs.Password = url, "admin", "secret"
	w.cfg.Store(&cs)
	return w
}

// A fake IP Webcam: streams frames at about 20 fps with Basic auth.
func TestHTTPSession(t *testing.T) {
	frame := testJPEG(t, 64, 48)
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "admin" || p != "secret" {
			rw.Header().Set("WWW-Authenticate", `Basic realm="cam"`)
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		rw.Header().Set("Content-Type", "multipart/x-mixed-replace;boundary=Ba4oTvQMY8ew04N8dcnM")
		fl := rw.(http.Flusher)
		for r.Context().Err() == nil {
			fmt.Fprintf(rw, "--Ba4oTvQMY8ew04N8dcnM\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
			_, _ = rw.Write(frame)
			_, _ = rw.Write([]byte("\r\n"))
			fl.Flush()
			sent.Add(1)
			time.Sleep(50 * time.Millisecond)
		}
	}))
	defer srv.Close()

	w := testWorker(srv.URL + "/video")
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	err := w.httpSession(ctx)
	if ctx.Err() == nil {
		t.Fatalf("session ended early: %v", err)
	}
	f := w.latest.Load()
	if f == nil || !bytes.Equal(f.JPEG, frame) {
		t.Fatal("no frame received")
	}
	if w.size.Width != 64 || w.size.Height != 48 || !w.isOnline() {
		t.Fatalf("size %v online %v", w.size, w.isOnline())
	}
	if n := sent.Load(); n < 20 {
		t.Fatalf("server sent only %d frames", n)
	}

	cs := w.settings()
	cs.Password = "wrong"
	w.cfg.Store(&cs)
	if err := w.httpSession(context.Background()); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("wrong password: %v", err)
	}
}

// A snapshot URL or a web page is reported instead of hanging.
func TestHTTPSessionNotStream(t *testing.T) {
	frame := testJPEG(t, 8, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/shot.jpg" {
			rw.Header().Set("Content-Type", "image/jpeg")
			_, _ = rw.Write(frame)
			return
		}
		rw.Header().Set("Content-Type", "text/html")
		_, _ = rw.Write([]byte("<html></html>"))
	}))
	defer srv.Close()
	for path, want := range map[string]string{"/shot.jpg": "single picture", "/": "not an MJPEG stream"} {
		err := testWorker(srv.URL + path).httpSession(context.Background())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// A camera that keeps the connection open but sends nothing is dropped.
func TestHTTPSessionStalled(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the stall timeout")
	}
	frame := testJPEG(t, 8, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=b")
		fmt.Fprintf(rw, "--b\r\nContent-Length: %d\r\n\r\n%s\r\n", len(frame), frame)
		rw.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	start := time.Now()
	err := testWorker(srv.URL).httpSession(context.Background())
	if err != errStalled {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d < streamIdle || d > streamIdle+3*time.Second {
		t.Fatalf("dropped after %v", d)
	}
}
