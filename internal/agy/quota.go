package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"modeltap/internal/api"
	"modeltap/internal/sys"
)

// Quota checks the sign-in of the agy home without a model request (FR-035.1). agy answers
// `-p "/quota"` without an agent turn, without quota use, and without a saved conversation.
// It returns the remaining quota per model group.
func (a *Agy) Quota(ctx context.Context) (string, *api.Error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.cfg.Path, a.command("-p", "/quota", "--output-format", "json")...)
	cmd.Env = a.Env("", nil)
	cmd.Dir = a.cfg.Home
	cmd.Stdin = strings.NewReader("")
	sys.KillOnCancel(cmd)
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if signInText.Match(out) || signInText.Match(stderr.Bytes()) {
		return "", a.loginError() // FR-028.7
	}
	var q struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window            string  `json:"window"`
						RemainingFraction float64 `json:"remaining_fraction"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if jerr := json.Unmarshal(bytes.TrimSpace(out), &q); jerr != nil {
		msg := "agy /quota printed no JSON"
		if err != nil {
			msg += ": " + err.Error()
		}
		if s := lastLine(stderr.String() + "\n" + string(out)); s != "" {
			msg += ": " + s
		}
		return "", &api.Error{Status: 500, Type: api.APIError, Message: msg}
	}
	if q.Status != "SUCCESS" {
		return "", &api.Error{Status: 500, Type: api.APIError, Message: fmt.Sprintf("agy /quota answered with the status %s: %s", q.Status, firstLine(q.Error))}
	}
	var parts []string
	for _, g := range q.Command.Data.Groups {
		var bs []string
		for _, b := range g.Buckets {
			bs = append(bs, fmt.Sprintf("%s %.1f%% left", b.Window, b.RemainingFraction*100))
		}
		parts = append(parts, g.Name+": "+strings.Join(bs, ", "))
	}
	if len(parts) == 0 {
		return "signed in, no quota groups reported", nil
	}
	return "signed in. " + strings.Join(parts, "; "), nil
}
