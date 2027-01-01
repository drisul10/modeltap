package media

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"modeltap/internal/api"
)

var pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
var jpegBytes = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, 64)...)

func lim() Limits {
	return Limits{MaxImageBytes: 1024, MaxImages: 3, MaxRedirects: 3, Timeout: 2 * time.Second}
}

func msgs(t *testing.T, content string) []api.Message {
	t.Helper()
	r, e := api.ParseRequest([]byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":` + content + `}]}`))
	if e != nil {
		t.Fatal(e)
	}
	return r.Messages
}

func b64img(mt string, b []byte) string {
	return fmt.Sprintf(`{"type":"image","source":{"type":"base64","media_type":%q,"data":%q}}`, mt, base64.StdEncoding.EncodeToString(b))
}

func wantErr(t *testing.T, e *api.Error, status int, typ, part string) {
	t.Helper()
	if e == nil || e.Status != status || e.Type != typ || !strings.Contains(e.Message, part) {
		t.Fatalf("want %d %s %q, got %v", status, typ, part, e)
	}
}

// FR-008.1: a base64 image passes to the run.
func TestFR008_1_Base64ImagePasses(t *testing.T) {
	m := msgs(t, `[`+b64img("image/png", pngBytes)+`]`)
	n, e := New(lim()).Prepare(context.Background(), m)
	if e != nil || n != 1 || m[0].Content[0].Source.Type != "base64" {
		t.Fatalf("%v %d", e, n)
	}
}

// FR-008.3: PDF and plain-text documents pass to the run.
func TestFR008_3_DocumentsPass(t *testing.T) {
	m := msgs(t, `[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}},
		{"type":"document","source":{"type":"text","media_type":"text/plain","data":"hello"}}]`)
	if _, e := New(lim()).Prepare(context.Background(), m); e != nil {
		t.Fatal(e)
	}
	m = msgs(t, `[{"type":"document","source":{"type":"base64","media_type":"application/zip","data":"AA=="}}]`)
	_, e := New(lim()).Prepare(context.Background(), m)
	wantErr(t, e, 400, api.InvalidRequest, "application/zip")
}

// FR-008.4: an unknown content block type gives HTTP 400 with the type.
func TestFR008_4_UnknownBlockTypeRefused(t *testing.T) {
	_, e := api.ParseRequest([]byte(`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"search_result","text":"x"}]}]}`))
	wantErr(t, e, 400, api.InvalidRequest, "search_result")
}

// FR-008.7: an unsupported media type, or bytes that do not match it, give HTTP 400.
func TestFR008_7_MediaTypeChecks(t *testing.T) {
	_, e := New(lim()).Prepare(context.Background(), msgs(t, `[`+b64img("image/bmp", pngBytes)+`]`))
	wantErr(t, e, 400, api.InvalidRequest, "image/bmp")
	_, e = New(lim()).Prepare(context.Background(), msgs(t, `[`+b64img("image/png", jpegBytes)+`]`))
	wantErr(t, e, 400, api.InvalidRequest, "do not match")
	_, e = New(lim()).Prepare(context.Background(), msgs(t, `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!!!"}}]`))
	wantErr(t, e, 400, api.InvalidRequest, "base64")
	for _, b := range [][]byte{jpegBytes, pngBytes, []byte("GIF89a....."), []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")} {
		if Sniff(b) == "" {
			t.Fatalf("sniff failed for %q", b[:4])
		}
	}
}

// FR-008.8: an image over the size limit gives HTTP 413.
func TestFR008_8_ImageTooLarge(t *testing.T) {
	big := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 2000)...)
	_, e := New(lim()).Prepare(context.Background(), msgs(t, `[`+b64img("image/png", big)+`]`))
	wantErr(t, e, 413, api.RequestTooLarge, "1024")
}

// FR-008.9: more images than the limit give HTTP 400, also when images sit in tool results.
func TestFR008_9_TooManyImages(t *testing.T) {
	img := b64img("image/png", pngBytes)
	_, e := New(lim()).Prepare(context.Background(), msgs(t, `[`+img+`,`+img+`,{"type":"tool_result","tool_use_id":"t","content":[`+img+`,`+img+`]}]`))
	wantErr(t, e, 400, api.InvalidRequest, "4 images")
}

func urlImg(u string) string {
	return fmt.Sprintf(`[{"type":"image","source":{"type":"url","url":%q}}]`, u)
}

// FR-008.2: a URL image is downloaded and passed as base64.
func TestFR008_2_URLImageDownloaded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}))
	defer srv.Close()
	l := lim()
	l.AllowLocal = true
	m := msgs(t, urlImg(srv.URL+"/a.png"))
	if _, e := New(l).Prepare(context.Background(), m); e != nil {
		t.Fatal(e)
	}
	s := m[0].Content[0].Source
	if s.Type != "base64" || s.MediaType != "image/png" || s.Data != base64.StdEncoding.EncodeToString(pngBytes) || s.URL != "" {
		t.Fatalf("%+v", s)
	}
	_, e := New(l).Prepare(context.Background(), msgs(t, urlImg("ftp://example.com/a.png")))
	wantErr(t, e, 400, api.InvalidRequest, "ftp://example.com/a.png")
}

// FR-008.5: a failed download gives HTTP 400 with the URL.
func TestFR008_5_FailedDownload(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	l := lim()
	l.AllowLocal = true
	_, e := New(l).Prepare(context.Background(), msgs(t, urlImg(srv.URL+"/missing.png")))
	wantErr(t, e, 400, api.InvalidRequest, srv.URL+"/missing.png")
	redirects := 0
	var loop *httptest.Server
	loop = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects++
		http.Redirect(w, r, loop.URL+"/next"+strconv.Itoa(redirects), http.StatusFound)
	}))
	defer loop.Close()
	_, e = New(l).Prepare(context.Background(), msgs(t, urlImg(loop.URL+"/start")))
	wantErr(t, e, 400, api.InvalidRequest, "redirects")
	if redirects != 4 {
		t.Fatalf("followed %d requests, want 4 (1 + 3 redirects)", redirects)
	}
}

// FR-008.10: a loopback, private, or link-local target is refused, also at a redirect hop.
func TestFR008_10_LocalAddressesRefused(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "image/png")
		w.Write(pngBytes)
	}))
	defer srv.Close()
	_, e := New(lim()).Prepare(context.Background(), msgs(t, urlImg(srv.URL+"/a.png")))
	wantErr(t, e, 400, api.InvalidRequest, "loopback, private, or link-local")
	if hits != 0 {
		t.Fatal("the local server was contacted")
	}
	// A redirect hop: the first server is allowed, the redirect target port is blocked.
	hop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/a.png", http.StatusFound)
	}))
	defer hop.Close()
	_, blockedPort, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	bp, _ := strconv.Atoi(blockedPort)
	p := New(lim())
	p.Blocked = func(ip net.IP, port int) bool { return port == bp }
	_, e = p.Prepare(context.Background(), msgs(t, urlImg(hop.URL+"/r")))
	wantErr(t, e, 400, api.InvalidRequest, "loopback, private, or link-local")
	if hits != 0 {
		t.Fatal("the redirect target was contacted")
	}
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "::1", "fe80::1", "fd00::1", "0.0.0.0", "100.64.1.1", "::ffff:127.0.0.1"} {
		if !IsLocal(net.ParseIP(s)) {
			t.Fatalf("%s not local", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1111"} {
		if IsLocal(net.ParseIP(s)) {
			t.Fatalf("%s local", s)
		}
	}
}

// FR-008.10: also the special ranges, the IPv6 forms of a local IPv4 address, and the addresses of this computer.
func TestFR008_10_SpecialAddresses(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "::1", "::ffff:127.0.0.1", "0.0.0.0", "0.0.0.1", "10.1.2.3", "100.64.0.1", "169.254.169.254", "192.0.0.8",
		"198.18.0.1", "240.0.0.1", "255.255.255.255", "::127.0.0.1", "64:ff9b::7f00:1", "64:ff9b:1::a00:1", "2002:7f00:1::", "2001:0:1::1", "fec0::1", "fd00::1", "fe80::1", "ff02::1"} {
		if !IsLocal(net.ParseIP(s)) {
			t.Errorf("%s is not local", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "2001:4860:4860::8888"} {
		if IsLocal(net.ParseIP(s)) {
			t.Errorf("%s is local", s)
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !IsLocal(n.IP) {
			t.Error("an address of this computer is not local")
		}
	}
}
