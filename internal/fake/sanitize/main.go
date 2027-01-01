// Command sanitize turns raw stream-json recordings into test fixtures.
// It removes session IDs, paths, signatures, and account fields.
//
// Usage: go run ./internal/fake/sanitize <raw.jsonl>:<fixture.jsonl> ...
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const zeroUUID = "00000000-0000-0000-0000-000000000000"

var (
	uuidRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	pathRe = regexp.MustCompile(`(/Users/[^\s"'<>]*|/private/[^\s"'<>]*|/tmp/[^\s"'<>]*)`)
	idRe   = regexp.MustCompile(`\b(msg|toolu|req)_[A-Za-z0-9]{10,}`)
	// Keys that describe the account or the machine, not the stream format.
	dropKeys = map[string]bool{
		"credential_expires_at": true, "overageDisabledReason": true, "overageEnabled": true,
		"overageStatus": true, "messaging_socket_path": true,
	}
	pathKeys = map[string]bool{"cwd": true, "original_cwd": true}
)

type state struct{ ids map[string]string }

func (s *state) str(v string) string {
	v = uuidRe.ReplaceAllString(v, zeroUUID)
	v = pathRe.ReplaceAllString(v, "/REDACTED")
	// Paths can also arrive split across input_json_delta fragments.
	if u := os.Getenv("USER"); u != "" {
		v = strings.ReplaceAll(v, u, "owner")
	}
	v = strings.ReplaceAll(v, "/Users", "/HOME")
	return idRe.ReplaceAllStringFunc(v, func(m string) string {
		if r, ok := s.ids[m]; ok {
			return r
		}
		prefix := m[:strings.IndexByte(m, '_')]
		r := fmt.Sprintf("%s_fixture%02d", prefix, len(s.ids)+1)
		s.ids[m] = r
		return r
	})
}

func (s *state) walk(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			switch {
			case dropKeys[k]:
				delete(t, k)
			case pathKeys[k]:
				t[k] = "/RUN"
			case k == "signature":
				if str, ok := x.(string); ok && str != "" {
					t[k] = "sig"
				}
			default:
				t[k] = s.walk(x)
			}
		}
		return t
	case []any:
		for i := range t {
			t[i] = s.walk(t[i])
		}
		return t
	case string:
		return s.str(t)
	default:
		return v
	}
}

func run(src, dst string) error {
	in, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	s := &state{ids: map[string]string{}}
	var out bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(in))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			return fmt.Errorf("%s: %w", src, err)
		}
		b, err := json.Marshal(s.walk(v))
		if err != nil {
			return err
		}
		out.Write(b)
		out.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return os.WriteFile(dst, out.Bytes(), 0o644)
}

func main() {
	for _, a := range os.Args[1:] {
		src, dst, ok := strings.Cut(a, ":")
		if !ok {
			fmt.Fprintln(os.Stderr, "argument must be <raw>:<fixture>")
			os.Exit(2)
		}
		if err := run(src, dst); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}
