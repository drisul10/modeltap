package config

import (
	"errors"
	"modeltap/internal/fake"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func mustErrKey(t *testing.T, err error, key, msgPart string) {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("want *config.Error, got %v", err)
	}
	if !strings.Contains(ce.Key, key) {
		t.Fatalf("error key %q does not name %q (%v)", ce.Key, key, err)
	}
	if msgPart != "" && !strings.Contains(ce.Error(), msgPart) {
		t.Fatalf("error %q does not contain %q", ce.Error(), msgPart)
	}
}

func TestTemplateParsesToDefaults(t *testing.T) {
	c, err := Parse([]byte(Template))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	for i := range want.Models {
		want.Models[i].ClaudeModel = strings.TrimPrefix(want.Models[i].ID, want.Models[i].Backend+"/")
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("template differs from defaults:\n got %+v\nwant %+v", c, want)
	}
}

// FR-017.10
func TestFR017_10_UnknownKeyAndWrongType(t *testing.T) {
	cases := []struct {
		name, toml, key string
	}{
		{"unknown top-level key", "listn = \"127.0.0.1:1\"\n", "listn"},
		{"unknown nested key", "[limits]\nmax_paralel = 2\n", "limits.max_paralel"},
		{"unknown key in a key section", "[keys.a]\ndangerously_skip_permissions = true\n", "keys.a.dangerously_skip_permissions"},
		{"wrong type int", "[limits]\nmax_parallel = \"three\"\n", "limits.max_parallel"},
		{"wrong type duration", "[limits]\nqueue_timeout = \"soon\"\n", "limits.queue_timeout"},
		{"wrong type bool", "[media]\nallow_local_image_urls = 1\n", "media.allow_local_image_urls"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml))
			mustErrKey(t, err, tc.key, "")
		})
	}
}

// FR-010.3
func TestFR010_3_NonLoopbackListenRefused(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8723", "192.168.1.5:8723", ":8723", "[::]:8723", "example.com:8723"} {
		_, err := Parse([]byte("listen = \"" + addr + "\"\n"))
		mustErrKey(t, err, "listen", "loopback")
	}
	if _, err := Parse([]byte("listen = \"127.0.0.1:9999\"\n")); err != nil {
		t.Fatalf("loopback refused: %v", err)
	}
}

// FR-011.13
func TestFR011_13_BypassPermissionsRefused(t *testing.T) {
	_, err := Parse([]byte("[keys.risky]\nagent = true\npermission_mode = \"bypassPermissions\"\n"))
	mustErrKey(t, err, "keys.risky", "risky")
	_, err = Parse([]byte("[keys.odd]\npermission_mode = \"yolo\"\n"))
	mustErrKey(t, err, "keys.odd", "odd")
	// "default" is not a --permission-mode value of Claude Code 2.1.337, and "auto" approves by itself.
	for _, m := range []string{"default", "auto"} {
		_, err = Parse([]byte("[keys.odd]\npermission_mode = \"" + m + "\"\n"))
		mustErrKey(t, err, "keys.odd", "odd")
	}
	for _, m := range []string{"dontAsk", "manual", "acceptEdits", "plan"} {
		if _, err := Parse([]byte("[keys.ok]\nagent = true\npermission_mode = \"" + m + "\"\n")); err != nil {
			t.Errorf("%s refused: %v", m, err)
		}
	}
}

// FR-003.6
func TestFR003_6_ProfileMissingOrAbsent(t *testing.T) {
	c := Default()
	mustErrKey(t, c.CheckRuntime(), "profile", "no profile")
	c.Profile = filepath.Join(t.TempDir(), "nope")
	mustErrKey(t, c.CheckRuntime(), "profile", "does not exist")
	c.Profile = t.TempDir()
	if err := c.CheckRuntime(); err != nil {
		t.Fatal(err)
	}
	c.Profile = "default"
	if err := c.CheckRuntime(); err != nil || c.ProfileDir() != "" {
		t.Fatalf("default profile: %v %q", err, c.ProfileDir())
	}
}

// FR-017.8
func TestFR017_8_ConfigInitKeepsFileWithoutForce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "config.toml")
	if err := WriteDefault(p, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "# ") {
		t.Fatal("default config has no comments")
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != fake.Mode(0o600) {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	os.WriteFile(p, []byte("profile = \"x\"\n"), 0o600)
	if err := WriteDefault(p, false); err == nil {
		t.Fatal("existing file replaced without --force")
	}
	if b, _ := os.ReadFile(p); string(b) != "profile = \"x\"\n" {
		t.Fatal("file changed")
	}
	if err := WriteDefault(p, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != Template {
		t.Fatal("--force did not replace the file")
	}
}

// FR-015.3
func TestFR015_3_NewConfigHasContentLoggingOff(t *testing.T) {
	c, err := Parse([]byte(Template))
	if err != nil {
		t.Fatal(err)
	}
	if c.Log.LogContent {
		t.Fatal("content logging is on in a new config")
	}
	if !strings.Contains(Template, "log_content = false") {
		t.Fatal("template does not say log_content = false")
	}
}

// FR-017.9
func TestFR017_9_ConfigShowPrintsEffectiveConfig(t *testing.T) {
	c, err := Parse([]byte("profile = \"/p\"\n[limits]\nmax_parallel = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"profile = '/p'", "max_parallel = 2", "max_queue = 20", "queue_timeout = '30s'", "claude-haiku-5-5"} {
		if !strings.Contains(s, want) {
			t.Fatalf("effective config lacks %q:\n%s", want, s)
		}
	}
	back, err := Parse(b)
	if err != nil {
		t.Fatalf("printed config does not parse: %v", err)
	}
	if back.Limits.MaxParallel != 2 {
		t.Fatal("round trip lost a value")
	}
}

func TestModelLookupAndKeyDefaults(t *testing.T) {
	c := Default()
	if m, ok := c.FindModel("haiku"); !ok || m.ID != "claude-haiku-5-5" {
		t.Fatalf("alias lookup: %+v %v", m, ok)
	}
	if _, ok := c.FindModel("gpt-5"); ok {
		t.Fatal("unknown model found")
	}
	k := c.Key("unknown")
	if k.PermissionMode != "dontAsk" || !reflect.DeepEqual(k.AgentTools, DefaultAgentTools) {
		t.Fatalf("key defaults: %+v", k)
	}
	_, err := Parse([]byte("[[models]]\nid = \"a\"\naliases = [\"a\"]\n"))
	mustErrKey(t, err, "models[0]", "twice")
}
