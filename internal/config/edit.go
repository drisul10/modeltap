package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// tableLine is the header of a TOML table, after which a key belongs to that table.
var tableLine = regexp.MustCompile(`^\s*\[\[?[A-Za-z0-9_."' -]+\]\]?\s*(#.*)?$`)

// quote writes a TOML string.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// Set changes top-level text values of a config file, and adds accounts to account_folders. It keeps every
// other line, so that the comments and the settings of the owner stay (FR-042.5). It checks the result, so
// that an unusual file gives an error and not a broken config.
func Set(text string, values, folders map[string]string) (string, error) {
	lines := strings.Split(text, "\n")
	for _, k := range slices.Sorted(maps.Keys(values)) {
		lines = setLine(lines, k, quote(values[k]))
	}
	if len(folders) > 0 {
		c, err := Parse([]byte(text))
		if err != nil {
			return "", err
		}
		all := maps.Clone(c.AccountFolders)
		if all == nil {
			all = map[string]string{}
		}
		maps.Copy(all, folders)
		if i := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "[account_folders]") }); i >= 0 {
			var add []string
			for _, n := range slices.Sorted(maps.Keys(folders)) {
				if _, ok := c.AccountFolders[n]; !ok {
					add = append(add, n+" = "+quote(folders[n]))
				}
			}
			lines = slices.Insert(lines, i+1, add...)
		} else {
			var in []string
			for _, n := range slices.Sorted(maps.Keys(all)) {
				in = append(in, n+" = "+quote(all[n]))
			}
			lines = setLine(lines, "account_folders", "{ "+strings.Join(in, ", ")+" }")
		}
	}
	out := strings.Join(lines, "\n")
	c, err := Parse([]byte(out))
	if err != nil {
		return "", err
	}
	have := map[string]string{"profile": c.Profile, "claude_path": c.ClaudePath, "codex_path": c.CodexPath, "codex_home": c.CodexHome,
		"agy_path": c.AgyPath, "agy_home": c.AgyHome, "agy_sign_in": c.AgySignIn, "opencode_path": c.OpenCodePath,
		"opencode_home": c.OpenCodeHome, "listen": c.Listen}
	for k, v := range values {
		if have[k] != v {
			return "", &Error{Key: k, Msg: fmt.Sprintf("modeltap could not change it. Set it to %s by hand", quote(v))}
		}
	}
	for k, v := range folders {
		if c.AccountFolders[k] != v {
			return "", &Error{Key: "account_folders", Msg: fmt.Sprintf("modeltap could not change it. Set %s = %s by hand", k, quote(v))}
		}
	}
	return out, nil
}

// setLine changes the line of a top-level key, or adds it before the first table.
func setLine(lines []string, key, value string) []string {
	is := regexp.MustCompile(`^\s*` + regexp.QuoteMeta(key) + `\s*=\s*(?:"[^"]*"|'[^']*'|[^"'#]*)\s*(#.*)?$`)
	end := len(lines)
	for i, l := range lines {
		if tableLine.MatchString(l) {
			end = i
			break
		}
		if m := is.FindStringSubmatch(strings.TrimSuffix(l, "\r")); m != nil {
			lines[i] = key + " = " + value
			if m[1] != "" {
				lines[i] += " " + m[1]
			}
			return lines
		}
	}
	for end > 0 && strings.HasPrefix(strings.TrimSpace(lines[end-1]), "#") { // the comment of the table
		end--
	}
	return slices.Insert(lines, end, key+" = "+value)
}
