// Package media checks image and document blocks and downloads URL images (FR-008).
package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"modeltap/internal/api"
)

// Limits are the media limits of the config.
type Limits struct {
	MaxImageBytes int64
	MaxImages     int
	MaxRedirects  int
	Timeout       time.Duration
	AllowLocal    bool
}

// Processor checks and downloads media.
type Processor struct {
	lim Limits
	// Blocked decides whether a connection to ip:port is refused. Tests replace it.
	Blocked func(ip net.IP, port int) bool
	client  *http.Client
}

var errBlocked = errors.New("local or private address")

// New returns a processor with the limits.
func New(lim Limits) *Processor {
	p := &Processor{lim: lim}
	p.Blocked = func(ip net.IP, _ int) bool { return !p.lim.AllowLocal && IsLocal(ip) }
	dialer := &net.Dialer{
		Timeout: lim.Timeout,
		// Control sees the address after DNS resolution, for the first request and for each
		// redirect hop, so a name that resolves to a local address is refused too (FR-008.10).
		Control: func(_, address string, _ syscall.RawConn) error {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			n, _ := strconv.Atoi(port)
			if ip := net.ParseIP(host); ip == nil || p.Blocked(ip, n) {
				return errBlocked
			}
			return nil
		},
	}
	p.client = &http.Client{
		Timeout: lim.Timeout,
		Transport: &http.Transport{
			Proxy:                 nil, // a proxy would hide the target address from the check
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   lim.Timeout,
			ResponseHeaderTimeout: lim.Timeout,
			MaxIdleConns:          4,
			IdleConnTimeout:       30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > lim.MaxRedirects {
				return fmt.Errorf("more than %d redirects", lim.MaxRedirects)
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to scheme %q", req.URL.Scheme)
			}
			return nil
		},
	}
	return p
}

// special are the address ranges that do not lead to a public server and that the net package does not know: this
// network, shared addresses, protocol assignments, benchmarks, reserved addresses, and the IPv6 forms that hold an
// IPv4 address (NAT64, 6to4, Teredo, and the old site-local range).
var special = prefixes("0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4",
	"64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2002::/16", "fec0::/10", "::/96")

func prefixes(list ...string) []*net.IPNet {
	var out []*net.IPNet
	for _, s := range list {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}

// IsLocal reports an address of this computer, of a private network, or of a special range (FR-008.10).
func IsLocal(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range special {
		if n.Contains(ip) {
			return true
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs { // a public address of this computer
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// ImageTypes are the accepted image media types (FR-008.7).
var ImageTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}

// Sniff returns the image type that the bytes start with, or "".
func Sniff(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg"
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return "image/gif"
	case len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

func allowedType(t string) bool {
	for _, a := range ImageTypes {
		if a == t {
			return true
		}
	}
	return false
}

// Prepare checks every image and document block of the messages, also inside tool results, and
// replaces URL image sources with base64 sources. It returns the image count (FR-008).
func (p *Processor) Prepare(ctx context.Context, msgs []api.Message) (int, *api.Error) {
	var images []*api.Block
	var docs []*api.Block
	for i := range msgs {
		for j := range msgs[i].Content {
			b := &msgs[i].Content[j]
			collect(b, &images, &docs)
			if b.Type == "tool_result" && b.Content != nil {
				for k := range b.Content.Blocks {
					collect(&b.Content.Blocks[k], &images, &docs)
				}
			}
		}
	}
	if len(images) > p.lim.MaxImages {
		return 0, api.Errorf(400, api.InvalidRequest, "the request has %d images. The limit is %d", len(images), p.lim.MaxImages)
	}
	for _, d := range docs {
		if e := checkDocument(d); e != nil {
			return 0, e
		}
	}
	for _, b := range images {
		if e := p.image(ctx, b); e != nil {
			return 0, e
		}
	}
	return len(images), nil
}

func collect(b *api.Block, images, docs *[]*api.Block) {
	switch b.Type {
	case "image":
		*images = append(*images, b)
	case "document":
		*docs = append(*docs, b)
	}
}

func checkDocument(b *api.Block) *api.Error {
	s := b.Source
	switch s.Type {
	case "base64":
		if s.MediaType != "application/pdf" {
			return api.Errorf(400, api.InvalidRequest, "document media type %q is not supported for base64 sources. Use application/pdf", s.MediaType)
		}
	case "text":
		if s.MediaType != "" && s.MediaType != "text/plain" {
			return api.Errorf(400, api.InvalidRequest, "document media type %q is not supported for text sources. Use text/plain", s.MediaType)
		}
	default: // also url and content sources, which would reach the CLI without a check
		return api.Errorf(400, api.InvalidRequest, "document source type %q is not supported. Use base64 for a PDF or text", s.Type)
	}
	return nil
}

func (p *Processor) image(ctx context.Context, b *api.Block) *api.Error {
	s := b.Source
	var data []byte
	declared := s.MediaType
	switch s.Type {
	case "base64":
		if !allowedType(declared) {
			return api.Errorf(400, api.InvalidRequest, "image media type %q is not supported. Use one of %s", declared, strings.Join(ImageTypes, ", "))
		}
		raw := strings.Map(func(r rune) rune {
			if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, s.Data)
		if int64(base64.StdEncoding.DecodedLen(len(raw))) > p.lim.MaxImageBytes+3 {
			return tooLarge(p.lim.MaxImageBytes)
		}
		var err error
		data, err = base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return api.Errorf(400, api.InvalidRequest, "image data is not valid base64")
		}
	case "url":
		var e *api.Error
		data, declared, e = p.download(ctx, s.URL)
		if e != nil {
			return e
		}
	default:
		return api.Errorf(400, api.InvalidRequest, "image source type %q is not supported", s.Type)
	}
	if int64(len(data)) > p.lim.MaxImageBytes {
		return tooLarge(p.lim.MaxImageBytes)
	}
	if got := Sniff(data); got == "" || got != declared {
		return api.Errorf(400, api.InvalidRequest, "image bytes do not match the media type %q", declared)
	}
	b.Source = &api.Source{Type: "base64", MediaType: declared, Data: base64.StdEncoding.EncodeToString(data)}
	return nil
}

func tooLarge(max int64) *api.Error {
	return api.Errorf(413, api.RequestTooLarge, "an image is larger than the limit of %d bytes", max)
}

// download gets an image over http or https within the limits (FR-008.2, FR-008.5, FR-008.10).
func (p *Processor) download(ctx context.Context, url string) ([]byte, string, *api.Error) {
	fail := func(reason string) *api.Error {
		return api.Errorf(400, api.InvalidRequest, "the image at %s could not be downloaded: %s", url, reason)
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		return nil, "", fail("only http and https URLs are supported")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", fail("the URL is not valid")
	}
	req.Header.Set("User-Agent", "modeltap")
	resp, err := p.client.Do(req)
	if err != nil {
		if errors.Is(err, errBlocked) {
			return nil, "", api.Errorf(400, api.InvalidRequest, "the image URL %s resolves to a loopback, private, or link-local address, which the config does not allow", url)
		}
		return nil, "", fail(shortErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fail(fmt.Sprintf("HTTP %d", resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.lim.MaxImageBytes+1))
	if err != nil {
		return nil, "", fail(shortErr(err))
	}
	if int64(len(data)) > p.lim.MaxImageBytes {
		return nil, "", tooLarge(p.lim.MaxImageBytes)
	}
	mt := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	if !allowedType(mt) {
		mt = Sniff(data)
		if mt == "" {
			return nil, "", api.Errorf(400, api.InvalidRequest, "the image at %s is not a JPEG, PNG, GIF, or WebP image", url)
		}
	}
	return data, mt, nil
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
