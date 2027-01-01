package config

import (
	"fmt"
	"os"
	"strings"

	"modeltap/internal/api"
	"modeltap/internal/sys"
)

// JevKey reads the TypeSafe key of the owner (FR-041.3). It reads the file each time, so that a new key
// works without a restart. The error has the status 404 when there is no file.
func (c *Config) JevKey() (string, *api.Error) {
	path := ExpandHome(c.JevKeyFile)
	fi, err := os.Stat(path)
	if err != nil {
		return "", api.Errorf(404, api.NotFound, "Jev is not set up. Save your TypeSafe key in %s", c.JevKeyFile)
	}
	if !sys.OnlyOwner(fi) {
		return "", &api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("other users can read %s. Run `chmod 600 %s`", c.JevKeyFile, c.JevKeyFile)}
	}
	b, err := os.ReadFile(path)
	k := strings.TrimSpace(string(b))
	if err != nil || k == "" || strings.ContainsAny(k, " \t\r\n") {
		return "", &api.Error{Status: 500, Type: api.APIError, NoRetry: true, Message: fmt.Sprintf("%s holds no TypeSafe key", c.JevKeyFile)}
	}
	return k, nil
}
