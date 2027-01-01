package contract

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A suite is the sample client of one official SDK. Every suite runs the same 12 cases.
type suite struct {
	name  string
	needs string   // a file that `make -C contract deps` creates
	image string   // the Docker image. Empty: the suite runs with a local tool
	args  []string // the command, in the folder of the suite
	env   []string // extra variables of the container
	build []string // a command that compiles the suite once, before its first run
}

// The images with the language tools. `make -C contract deps` gets them.
var (
	phpImage    = envOr("MODELTAP_PHP_IMAGE", "modeltap-contract-php")
	javaImage   = envOr("MODELTAP_JAVA_IMAGE", "maven:3-eclipse-temurin-21-alpine")
	rubyImage   = envOr("MODELTAP_RUBY_IMAGE", "ruby:3.4-alpine")
	dotnetImage = envOr("MODELTAP_DOTNET_IMAGE", "mcr.microsoft.com/dotnet/sdk:10.0-alpine")
)

var allSuites = []suite{
	{name: "python", needs: ".venv/bin/python", args: []string{".venv/bin/python", "contract.py"}},
	{name: "typescript", needs: "node_modules/@anthropic-ai/sdk/package.json", args: []string{"node", "contract.ts"}},
	{name: "php", needs: "vendor/autoload.php", image: phpImage, args: []string{"php", "contract.php"}},
	{name: "go", needs: "go.sum", args: []string{"go", "run", "."}},
	{name: "java", needs: "lib", image: javaImage, args: []string{"java", "-cp", "lib/*", "Contract.java"}},
	{name: "ruby", needs: "vendor/bundle", image: rubyImage, args: []string{"bundle", "exec", "ruby", "contract.rb"},
		env: []string{"BUNDLE_PATH=vendor/bundle", "BUNDLE_FROZEN=1"}},
	{name: "csharp", needs: "packages/anthropic", image: dotnetImage, args: []string{"dotnet", "out/contract.dll"},
		env:   []string{"DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1"},
		build: []string{"dotnet", "build", "--no-restore", "-v", "q", "-o", "out"}},
}

// suites returns the suites to run: all, or the names in MODELTAP_SDKS.
func suites(t *testing.T) []suite {
	t.Helper()
	names := strings.Fields(os.Getenv("MODELTAP_SDKS"))
	if len(names) == 0 {
		return allSuites
	}
	var out []suite
	for _, n := range names {
		i := slices.IndexFunc(allSuites, func(s suite) bool { return s.name == n })
		if i < 0 {
			t.Fatalf("MODELTAP_SDKS: no suite %q", n)
		}
		out = append(out, allSuites[i])
	}
	return out
}

func (s suite) dir() string {
	dir := s.name
	if dir == "typescript" {
		dir = "ts"
	}
	abs, _ := filepath.Abs(filepath.Join("../../contract", dir))
	return abs
}

// command returns args as a command in the folder of the suite. A container gets the folder at /app.
func (s suite) command(mode string, args, env []string) *exec.Cmd {
	if s.image != "" {
		d := []string{"docker", "run", "--rm", "--pull=never", "-v", s.dir() + ":/app:" + mode, "-w", "/app"}
		for _, e := range append(slices.Clone(s.env), env...) {
			name, _, _ := strings.Cut(e, "=")
			d = append(d, "-e", name) // docker reads the value from its own environment
		}
		args = append(append(d, s.image), args...)
	}
	bin := args[0]
	if strings.Contains(bin, "/") {
		bin = filepath.Join(s.dir(), bin)
	}
	cmd := exec.Command(bin, args[1:]...)
	cmd.Dir = s.dir()
	cmd.Env = append(append(os.Environ(), s.env...), env...)
	return cmd
}

var builds sync.Map // suite name -> func() (string, error)

// prepare checks the files and the image of the suite, and compiles it once.
func (s suite) prepare(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(s.dir(), s.needs)); err != nil {
		t.Fatalf("%s is missing in %s. Run `make -C contract deps`", s.needs, s.dir())
	}
	if s.image != "" {
		if out, err := exec.Command("docker", "image", "inspect", "-f", "{{.Id}}", s.image).CombinedOutput(); err != nil {
			t.Fatalf("no Docker image %s. Run `make -C contract deps` (%s)", s.image, strings.TrimSpace(string(out)))
		}
	}
	if s.build == nil {
		return
	}
	once, _ := builds.LoadOrStore(s.name, sync.OnceValues(func() (string, error) {
		out, err := s.command("rw", s.build, nil).CombinedOutput()
		return string(out), err
	}))
	if out, err := once.(func() (string, error))(); err != nil {
		t.Fatalf("%s: build failed: %v\n%s", s.name, err, out)
	}
}

// runSuite runs the 12 cases of one SDK against modeltap on this port. All cases must pass.
// No SDK retries a response with x-should-retry: false, so each suite makes 9 logged requests.
func runSuite(t *testing.T, s suite, port, data, keyName, key, model, text string) {
	t.Helper()
	s.prepare(t)
	host := "127.0.0.1"
	if s.image != "" {
		host = "host.docker.internal" // the container reaches the Mac's 127.0.0.1
	}
	out, err := s.command("ro", s.args, []string{"ANTHROPIC_BASE_URL=http://" + host + ":" + port, "ANTHROPIC_API_KEY=" + key,
		"MODELTAP_MODEL=" + model, "MODELTAP_TEXT=" + text}).CombinedOutput()
	t.Logf("%s suite with %s:\n%s", s.name, model, out)
	pass := strings.Count(string(out), "PASS ")
	if err != nil || strings.Contains(string(out), "FAIL ") || pass != 12 {
		t.Fatalf("%s suite with %s: %d of 12 cases passed (%v)", s.name, model, pass, err)
	}
	if n := loggedRequests(t, data, keyName); n != 9 {
		t.Fatalf("%s with %s: %d logged requests, want 9 (an SDK retried)", s.name, model, n)
	}
}
