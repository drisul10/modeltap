package fake

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// runAgy is the fake agy: `--version`, `conversations clean --yes <id>...` (records the IDs in
// cleaned.txt and does not count as a start), and print mode, which reads standard input to its end
// and then replays the stream-json lines of the run.
func runAgy() int {
	bin := filepath.Dir(os.Args[0])
	sc, ok := loadScenario("agy", bin)
	if !ok {
		return 3
	}
	args := os.Args[1:]
	switch {
	case slices.Equal(args, []string{"--version"}):
		v := sc.Version
		if v == "" {
			v = "1.5.25"
		}
		fmt.Println(v)
		return 0
	case len(args) >= 2 && args[0] == "conversations" && args[1] == "clean":
		var ids []string
		for _, a := range args[2:] {
			if !strings.HasPrefix(a, "-") {
				ids = append(ids, a)
			}
		}
		f, err := os.OpenFile(filepath.Join(bin, "cleaned.txt"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return 1
		}
		defer f.Close()
		for _, id := range ids {
			fmt.Fprintln(f, id)
		}
		return 0
	case slices.Contains(args, "-p"):
		return replay(bin, sc, AgyFixture, `{"event":"fake_big","pad":"%s"}`)
	}
	fmt.Fprintln(os.Stderr, "fake agy: unknown command", args)
	return 2
}

// Cleaned returns the conversation IDs that `agy conversations clean` got, in order.
func Cleaned(link string) []string {
	b, err := os.ReadFile(filepath.Join(filepath.Dir(link), "cleaned.txt"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(b))
}
