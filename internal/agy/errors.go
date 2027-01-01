package agy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/backend"
)

const badModelText = "invalid model selection"

// The error texts that modeltap maps. Only "invalid model selection" and the image refusal come from
// recorded runs. The sign-in and usage-limit texts are guesses (synthetic fixtures).
var (
	signInText     = regexp.MustCompile(`(?i)\b(not signed in|not logged in|sign in again|log in again|please sign in|sign-in required|login required|unauthenticated|authentication required|authentication failed)\b`)
	usageLimitText = regexp.MustCompile(`(?i)(RESOURCE_EXHAUSTED|usage limit|quota exceeded|exceeded your quota)`)
	overloadedText = regexp.MustCompile(`(?i:\boverloaded\b)|\bUNAVAILABLE\b`) // UNAVAILABLE is the gRPC status, in capitals
	resetsInText   = regexp.MustCompile(`(?i)resets? in\s+((?:\d+\s*[hms]\s*)+)`)
	durationPart   = regexp.MustCompile(`(\d+)\s*([hms])`)
)

// resultFailure maps a result whose status is not SUCCESS (FR-030.6). A usage limit returns the
// plan status and true, which pauses the agy backend (FR-034.2).
func resultFailure(status, msg string, login *api.Error, now time.Time) (*api.Error, *backend.RateLimit, bool) {
	switch {
	case strings.HasPrefix(msg, badModelText): // first, because this text has the model name of the client
	case signInText.MatchString(msg):
		return login, nil, false // FR-028.7
	case usageLimitText.MatchString(msg):
		rl := &backend.RateLimit{Status: "rejected"}
		if d := resetsIn(msg); d > 0 {
			rl.ResetsAt = now.Add(d).Unix()
		}
		return &api.Error{Status: 429, Type: api.RateLimit, Message: "the Google plan limit of agy is reached: " + firstLine(msg),
			RetryAfter: backend.RetryAfter(rl, now)}, rl, true
	case overloadedText.MatchString(msg):
		return &api.Error{Status: 529, Type: api.Overloaded, Message: "agy reports that the Gemini servers are overloaded: " + firstLine(msg)}, nil, false
	}
	text := firstLine(msg)
	if text == "" {
		text = fmt.Sprintf("the agy run ended with the status %s", status)
	}
	return &api.Error{Status: 500, Type: api.APIError, Message: text}, nil, false
}

// resetsIn reads a wait such as "resets in 2h 10m".
func resetsIn(msg string) time.Duration {
	m := resetsInText.FindStringSubmatch(msg)
	if m == nil {
		return 0
	}
	var d time.Duration
	for _, p := range durationPart.FindAllStringSubmatch(m[1], -1) {
		n, _ := strconv.Atoi(p[1])
		switch p[2] {
		case "h", "H":
			d += time.Duration(n) * time.Hour
		case "m", "M":
			d += time.Duration(n) * time.Minute
		default:
			d += time.Duration(n) * time.Second
		}
	}
	return d
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// loginError tells the owner to sign in once in the agy home (FR-028.7). modeltap starts no sign-in.
// account is the name of an account, or "" for the agy home of modeltap.
func loginError(account, home, path string) *api.Error {
	if account != "" {
		return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
			Message: fmt.Sprintf("the account %s is not signed in. Sign in once in a terminal with `HOME=%s %s=1 %s`, then retry", account, home, FileLogin, path)}
	}
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("agy is not signed in in the agy home %s. Sign in once in a terminal with `HOME=%s %s`, then retry", home, home, path)}
}

func mcpFailure(name string) *api.Error {
	return &api.Error{Status: 500, Type: api.APIError, NoRetry: true,
		Message: fmt.Sprintf("the agy run would start the MCP server %q, which modeltap does not allow", name)}
}

// configuredMCPServer returns the first MCP server that the agy home configures, globally or in a
// plugin, or "". agy starts these servers in every session (FR-029.5). Only the server names are read.
func configuredMCPServer(home string) string {
	files := []string{filepath.Join(home, ".gemini", "config", "mcp_config.json")}
	plugins, _ := filepath.Glob(filepath.Join(home, ".gemini", "config", "plugins", "*", "mcp_config.json"))
	for _, f := range append(files, plugins...) {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var c struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if json.Unmarshal(b, &c) != nil || len(c.MCPServers) == 0 {
			continue
		}
		names := make([]string, 0, len(c.MCPServers))
		for n := range c.MCPServers {
			names = append(names, n)
		}
		sort.Strings(names)
		return names[0]
	}
	return ""
}

// firstName reads the first server name of an init field that lists MCP servers as names or as
// objects with a name.
func firstName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return ""
	}
	for _, it := range list {
		var s string
		if json.Unmarshal(it, &s) == nil && s != "" {
			return s
		}
		var o struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(it, &o) == nil && o.Name != "" {
			return o.Name
		}
	}
	return ""
}
