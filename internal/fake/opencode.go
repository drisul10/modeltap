package fake

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// runOpenCode is the fake opencode: `--version`, `auth list`, `session delete --standalone <id>`
// (records the ID in cleaned.txt and does not count as a start), and `run`, which reads standard input
// to its end and then replays the lines of the run. AuthList of the scenario is the output of `auth list`.
func runOpenCode() int {
	bin := filepath.Dir(os.Args[0])
	sc, ok := loadScenario("opencode", bin)
	if !ok {
		return 3
	}
	args := os.Args[1:]
	switch {
	case slices.Equal(args, []string{"--version"}):
		v := sc.Version
		if v == "" {
			v = "2.6.4"
		}
		fmt.Println("opencode v" + v)
		return 0
	case len(args) >= 2 && args[0] == "auth" && args[1] == "list":
		if sc.AuthList == "" {
			sc.AuthList = "OpenCode Go  stored"
		}
		fmt.Println(sc.AuthList)
		return 0
	case len(args) == 4 && args[0] == "session" && args[1] == "delete":
		f, err := os.OpenFile(filepath.Join(bin, "cleaned.txt"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return 1
		}
		defer f.Close()
		fmt.Fprintln(f, args[3])
		return 0
	case len(args) > 0 && args[0] == "run":
		return replay(bin, sc, OpenCodeFixture, `{"type":"fake_big","pad":"%s"}`)
	}
	fmt.Fprintln(os.Stderr, "fake opencode: unknown command", args)
	return 2
}
