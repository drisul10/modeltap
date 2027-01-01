package cli

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// errStopped means that the user ended the questions, for example with Ctrl-D.
var errStopped = errors.New("stopped. Run `modeltap setup` to go on")

// ask prints a question and reads one line.
func (a *app) ask(question string) (string, error) {
	fmt.Fprint(a.stdout, clean(question)+" ")
	l, err := a.stdin.ReadString('\n')
	if err != nil && l == "" {
		fmt.Fprintln(a.stdout)
		return "", errStopped
	}
	return strings.TrimSpace(l), nil
}

// yes asks a question with two answers. Return takes the default.
func (a *app) yes(question string, def bool) (bool, error) {
	hint := " [y/N]"
	if def {
		hint = " [Y/n]"
	}
	for {
		s, err := a.ask(question + hint)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(s) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		fmt.Fprintln(a.stdout, "Type y or n.")
	}
}

// say prints one line.
func (a *app) say(format string, args ...any) {
	fmt.Fprintln(a.stdout, clean(fmt.Sprintf(format, args...)))
}

// clean takes the control characters out of a text. The names of folders and models can come from other
// people, and a control character can change what the terminal shows.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}
