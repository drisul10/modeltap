package cli

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modeltap/internal/fake"
	"modeltap/internal/server"
)

// FR-037.1, FR-035.1, FR-035.2: serve and doctor with an opencode home.
func TestFR037_1_ServeAndDoctorWithOpenCode(t *testing.T) {
	dir := t.TempDir()
	link := fake.InstallOpenCode(t, dir, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}})
	home := filepath.Join(dir, "opencode-home")
	os.MkdirAll(home, 0o700)
	e := newEnv(t, fake.Scenario{Runs: []fake.Run{{Fixture: "plain"}}}, "")
	b, _ := os.ReadFile(e.cfg) // the opencode keys go above the [limits] table
	os.WriteFile(e.cfg, append([]byte(fmt.Sprintf("opencode_path = %q\nopencode_home = %q\n", link, home)), b...), 0o600)

	code, out, _ := e.run("doctor")
	for _, want := range []string{"ok    opencode binary " + link, "ok    opencode version opencode 2.6.4", "ok    opencode home " + home, "ok    opencode sign-in signed in"} {
		if code != 0 || !has(out, want) {
			t.Fatalf("doctor %d has no %q:\n%s", code, want, out)
		}
	}
	if n := fake.Starts(link); n != 0 {
		t.Fatalf("doctor started %d runs", n)
	}

	e.serve(t)
	st, err := server.Call(filepath.Join(e.data, "modeltap.sock"), server.ControlRequest{Cmd: "status"})
	if err != nil || st.Status.BackendVersions["opencode"] != "2.6.4" {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, out, _ := e.run("status"); !strings.Contains(out, "opencode version:") {
		t.Fatalf("status output:\n%s", out)
	}
	req, _ := http.NewRequest("POST", "http://"+e.listen+"/v1/messages", strings.NewReader(`{"model":"opencode/deepseek-v4.1-flash","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`))
	req.Header.Set("x-api-key", e.key(t, "k"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("x-modeltap-backend-version") != "2.6.4" {
		t.Fatalf("request %d %v", resp.StatusCode, resp.Header)
	}
}
