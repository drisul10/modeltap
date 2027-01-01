package cli

import (
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"modeltap/internal/config"
	"modeltap/internal/keys"
	"modeltap/internal/store"
)

// envVars names the variables of a project: those of the official Anthropic SDKs, or those of the
// TypeSafe SDK for Jev (FR-039.1, FR-041.5).
type envVars struct{ url, key, model string }

var (
	messagesVars = envVars{"ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "MODELTAP_MODEL"}
	jevVars      = envVars{"TYPESAFE_BASE_URL", "TYPESAFE_API_KEY", "TYPESAFE_DEFAULT_MODEL"}
)

func (v envVars) lines(listen, key, model string) string {
	return fmt.Sprintf("%s=http://%s\n%s=%s\n%s=%s\n", v.url, listen, v.key, key, v.model, model)
}

// modelText is the form of a model name.
var modelText = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+\[\]-]*$`)

// projectModel checks the model name of a project and returns the variables that hold it. An empty name
// gives the first model of the list.
func projectModel(c *config.Config, model string) (string, envVars, error) {
	if model == config.BackendJev || strings.HasPrefix(model, config.BackendJev+"/") { // FR-041.5
		model = strings.TrimPrefix(strings.TrimPrefix(model, config.BackendJev), "/")
		if model == "" {
			model = "jev-latest"
		}
		if !modelText.MatchString(model) {
			return "", jevVars, fmt.Errorf("%q is not a model name", model)
		}
		return model, jevVars, nil
	}
	if model != "" {
		if !modelText.MatchString(model) { // it goes into a .env file
			return "", messagesVars, fmt.Errorf("%q is not a model name", model)
		}
		if _, _, e := c.ResolveModel(model); e != nil {
			return "", messagesVars, errors.New(e.Message)
		}
		return model, messagesVars, nil
	}
	if ms := c.ActiveModels(); len(ms) > 0 {
		model = ms[0].ID
		if !strings.HasPrefix(model, ms[0].BackendName()+"/") {
			model = ms[0].BackendName() + "/" + model
		}
	}
	return model, messagesVars, nil
}

// suggestedModel is the model that connect offers: the middle one of the first provider that is on.
func suggestedModel(c *config.Config) string {
	for _, m := range []string{"claude/sonnet", "codex/gpt-6.2-sol", "agy/gemini-4-neon-medium", "opencode/deepseek-v4.1-flash"} {
		p, _, _ := strings.Cut(m, "/")
		if !c.HasBackend(p) {
			continue
		}
		if _, _, e := c.ResolveModel(m); e == nil {
			return m
		}
	}
	m, _, _ := projectModel(c, "")
	return m
}

// envLine is the form of a variable in a .env file.
var envLine = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$`)

// envValues reads the variables of a .env file. A later line wins.
func envValues(text string) map[string]string {
	out := map[string]string{}
	for _, l := range strings.Split(text, "\n") {
		m := envLine.FindStringSubmatch(strings.TrimSuffix(l, "\r"))
		if m == nil {
			continue
		}
		v := m[2]
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && strings.IndexByte(v[1:], v[0]) >= 0 {
			v = v[1 : 1+strings.IndexByte(v[1:], v[0])]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		out[m[1]] = v
	}
	return out
}

// project is a folder with its .env file as connect finds it.
type project struct {
	folder  string // absolute, without links
	env     string // path of the .env file
	text    string // its content
	exists  bool   // the .env file exists
	vals    map[string]string
	key     string // name of the modeltap key in it, or ""
	keyVars envVars
}

// openProject reads the .env file of a folder and looks for a modeltap key in it.
func openProject(ks *keys.Store, folder string) (*project, error) {
	folder, err := filepath.Abs(config.ExpandHome(folder))
	if err != nil {
		return nil, err
	}
	if r, err := filepath.EvalSymlinks(folder); err == nil {
		folder = r
	}
	if st, err := os.Stat(folder); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", folder)
	}
	p := &project{folder: folder, env: filepath.Join(folder, ".env")}
	b, err := readProjectFile(p.env)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	p.exists, p.text, p.vals = err == nil, string(b), envValues(string(b))
	for _, v := range []envVars{messagesVars, jevVars} {
		if n, err := ks.Name(p.vals[v.key]); err != nil {
			return nil, err
		} else if n != "" {
			p.key, p.keyVars = n, v
			break
		}
	}
	return p, nil
}

// taken lists the variables of v that have a value which is not from modeltap.
func (p *project) taken(v envVars) []string {
	var out []string
	for _, n := range []string{v.url, v.key} {
		if p.vals[n] != "" {
			out = append(out, n)
		}
	}
	return out
}

// newEnvText puts the lines of modeltap at the end of the .env text. An older value of the same variable
// stays in the file as a comment, so that connect loses nothing.
func newEnvText(text, name, lines string) string {
	set := envValues(lines)
	var out []string
	for _, l := range strings.Split(strings.TrimRight(text, "\r\n"), "\n") {
		if m := envLine.FindStringSubmatch(strings.TrimSuffix(l, "\r")); m != nil {
			if _, ok := set[m[1]]; ok {
				l = "# " + l
			}
		}
		out = append(out, l)
	}
	head := strings.TrimLeft(strings.Join(out, "\n"), "\n")
	if head != "" {
		head += "\n\n"
	}
	return head + "# modeltap, key name: " + name + "\n" + lines
}

// setEnvValue changes the value of one variable that the file has. An export and a comment stay.
func setEnvValue(text, name, value string) string {
	ls := strings.Split(text, "\n")
	for i := len(ls) - 1; i >= 0; i-- {
		if m := envLine.FindStringSubmatch(ls[i]); m != nil && m[1] == name {
			old := strings.TrimSuffix(ls[i], "\r")
			eq := strings.IndexByte(old, '=')
			note := ""
			if v := strings.TrimLeft(old[eq+1:], " \t"); v != "" && v[0] != '"' && v[0] != '\'' {
				if j := strings.Index(v, " #"); j >= 0 {
					note = v[j:]
				}
			} else if v != "" {
				if j := strings.IndexByte(v[1:], v[0]); j >= 0 {
					note = v[j+2:]
				}
			}
			ls[i] = old[:eq+1] + value + strings.TrimRight(note, " \t") + ls[i][len(old):]
			return strings.Join(ls, "\n")
		}
	}
	return strings.TrimRight(text, "\n") + "\n" + name + "=" + value + "\n"
}

var notKeyName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// freeKeyName returns the name of a new key: the folder name, with a number when an active key has it.
func freeKeyName(ks *keys.Store, folder string) (string, error) {
	base := strings.Trim(notKeyName.ReplaceAllString(filepath.Base(folder), "-"), "-._")
	if len(base) > 50 {
		base = base[:50]
	}
	if base == "" {
		base = "project"
	}
	list, err := ks.List(false)
	if err != nil {
		return "", err
	}
	name := base
	for i := 2; slices.ContainsFunc(list, func(k keys.Info) bool { return k.Name == name }); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name, nil
}

// notHome refuses a folder that holds every project: the home folder and the folders above it.
func notHome(folder string) error {
	home, _ := os.UserHomeDir()
	for d := realPath(home); ; d = filepath.Dir(d) {
		if folder == d {
			return fmt.Errorf("%s is not a project folder. Name the folder of one project", tilde(folder))
		}
		if d == filepath.Dir(d) {
			return nil
		}
	}
}

// errTracked stops a connect that would put a key into git.
var errTracked = errors.New("git tracks the .env file of this folder, so a key in it could be published. Run `git rm --cached .env`, and try again")

// connectProject gives the project a key (FR-045.1 to FR-045.3). The key goes to the .env file only.
func connectProject(c *config.Config, ks *keys.Store, p *project, name, model string) (string, error) {
	model, vars, err := projectModel(c, model)
	if err != nil {
		return "", err
	}
	if err := notHome(p.folder); err != nil {
		return "", err
	}
	state := p.git()
	if state == gitTracked {
		return "", errTracked
	}
	if name == "" {
		if name, err = freeKeyName(ks, p.folder); err != nil {
			return "", err
		}
	}
	if state == gitOpen || state == gitUnknown { // before the key is in the file
		if err := p.ignore(); err != nil {
			return "", err
		}
		if state == gitOpen && p.git() != gitIgnored {
			return "", errors.New("git still does not ignore the .env file of this folder, so a key in it could be published. Add .env to your .gitignore, and try again")
		}
	}
	key, err := ks.Create(name)
	if err != nil {
		return "", err
	}
	if err := replaceFile(p.env, newEnvText(p.text, name, vars.lines(c.Listen, key, model)), 0o600); err != nil {
		ks.Revoke(name)
		return "", err
	}
	return name, ks.SetProject(name, p.folder, model)
}

// note records the folder of a project whose key an older version made (FR-045.5).
func (p *project) note(ks *keys.Store) error {
	if p.key == "" {
		return nil
	}
	return ks.SetProject(p.key, p.folder, p.vals[p.keyVars.model])
}

// tilde shortens a path in the home folder.
func tilde(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	for _, h := range []string{home, realPath(home)} {
		if p == h {
			return "~"
		}
		if r, ok := strings.CutPrefix(p, h+string(filepath.Separator)); ok {
			return "~" + string(filepath.Separator) + r
		}
	}
	return p
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// openKeys opens the key store of the config.
func openKeys(c *config.Config) (*sql.DB, *keys.Store, error) {
	db, err := store.Open(c.DBPath())
	if err != nil {
		return nil, nil, err
	}
	return db, keys.New(db), nil
}

// connect gives a project folder its key (FR-045.1). It changes the model of a folder that has one.
func (a *app) connect(args []string) int {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	model := fs.String("model", "", "model of the project, for example claude/sonnet")
	name := fs.String("name", "", "name of the key (default: the folder name)")
	replace := fs.Bool("replace", false, "replace the Anthropic settings that the .env file has. The old lines stay as comments")
	folder := "."
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") { // the folder can come before the options
		folder, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 1 && folder == "." {
		folder = fs.Arg(0)
	} else if fs.NArg() > 0 {
		fmt.Fprintln(a.stderr, "usage: modeltap connect [folder] [--model <model>] [--name <key name>] [--replace]")
		return 2
	}
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	db, ks, err := openKeys(&c)
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	p, err := openProject(ks, folder)
	if err != nil {
		return a.fail(err)
	}
	if err := a.connectOpen(&c, ks, p, *name, *model, *replace); err != nil {
		return a.fail(err)
	}
	return 0
}

// connectOpen connects the project, or changes its model, and prints the result.
func (a *app) connectOpen(c *config.Config, ks *keys.Store, p *project, name, model string, replace bool) error {
	p, err := openProject(ks, p.folder) // the file can have changed while a question waited
	if err != nil {
		return err
	}
	if p.key != "" {
		if err := p.note(ks); err != nil {
			return err
		}
		if model == "" {
			a.say("%s is connected with the key %s and the model %s.", tilde(p.folder), p.key, or(p.vals[p.keyVars.model], "of each request"))
			return nil
		}
		m, vars, err := projectModel(c, model)
		if err != nil {
			return err
		}
		if vars != p.keyVars {
			return fmt.Errorf("%s uses the key %s for another API. Use another folder, or remove its lines from .env first", tilde(p.folder), p.key)
		}
		if err := replaceFile(p.env, setEnvValue(p.text, vars.model, m), 0o600); err != nil {
			return err
		}
		a.say("%s now uses the model %s.", tilde(p.folder), m)
		return ks.SetProject(p.key, p.folder, m)
	}
	if model == "" {
		model = suggestedModel(c)
	}
	_, vars, err := projectModel(c, model)
	if err != nil {
		return err
	}
	if t := p.taken(vars); len(t) > 0 && !replace {
		return fmt.Errorf("%s already sets %s. Add --replace to use modeltap. The old lines stay in the file as comments", tilde(p.env), strings.Join(t, " and "))
	}
	state := p.git()
	name, err = connectProject(c, ks, p, name, model)
	if err != nil {
		return err
	}
	a.say("Connected %s. Its key %s and its settings are in .env.", tilde(p.folder), name)
	switch state {
	case gitOpen:
		a.say("Added .env to .gitignore, so that git does not publish the key.")
	case gitUnknown:
		a.say("git gave no answer for this folder. Before you publish it, make sure that git ignores the .env file.")
	}
	a.say("The code reads the model from %s, now %s. Change it with `modeltap connect --model <model>`.", vars.model, strings.TrimPrefix(model, config.BackendJev+"/"))
	return nil
}

// projects lists the projects that have a key (FR-045.4).
func (a *app) projects(args []string) int {
	if len(args) > 0 {
		fmt.Fprintln(a.stderr, "usage: modeltap projects")
		return 2
	}
	c, err := a.load()
	if err != nil {
		return a.fail(err)
	}
	db, ks, err := openKeys(&c)
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	list, err := ks.List(false)
	if err != nil {
		return a.fail(err)
	}
	if len(list) == 0 {
		a.say("No project uses modeltap yet. Run `modeltap connect` in a project folder.")
		return 0
	}
	used, err := usedModels(db)
	if err != nil {
		return a.fail(err)
	}
	slices.SortStableFunc(list, func(x, y keys.Info) int { return y.LastUsed.Compare(x.LastUsed) })
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROJECT\tFOLDER\tMODELS\tREQUESTS\tLAST USED")
	unknown := false
	for _, k := range list {
		folder, model := "unknown", k.Model
		if k.Folder == "" {
			unknown = true
		} else {
			folder = tilde(k.Folder)
			if p, err := openProject(ks, k.Folder); err != nil {
				folder += " (missing)"
				if _, err := os.Stat(k.Folder); err == nil {
					folder = strings.TrimSuffix(folder, " (missing)") + " (.env is not readable)"
				}
			} else if p.key == k.Name && p.vals[p.keyVars.model] != "" {
				model = p.vals[p.keyVars.model] // the owner can edit the file
			}
		}
		u := used[k.Name]
		var ms []string
		if model != "" {
			ms = append(ms, model)
		}
		for _, m := range u.models {
			if !sameModel(&c, m, model) {
				ms = append(ms, m)
			}
		}
		if len(ms) > 3 {
			ms = append(ms[:3], fmt.Sprintf("%d more", len(ms)-3))
		}
		last := "never"
		if !k.LastUsed.IsZero() {
			last = k.LastUsed.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", k.Name, plain(folder), or(plain(strings.Join(ms, ", ")), "-"), u.requests, last)
	}
	tw.Flush()
	if unknown {
		a.say("\nFor an unknown folder, run `modeltap` in that project one time.")
	}
	return 0
}

// sameModel reports whether the log name of a model means the model of the project.
func sameModel(c *config.Config, logged, model string) bool {
	if model == "" {
		return false
	}
	name := func(s string) string {
		m, _, e := c.ResolveModel(s)
		if e != nil {
			return s
		}
		return or(m.Account, m.BackendName()) + "/" + m.ClaudeModel
	}
	return name(logged) == name(model)
}

type keyUse struct {
	models   []string // the last used first
	requests int
}

// usedModels reads the models of each key from the request log.
func usedModels(db *sql.DB) (map[string]keyUse, error) {
	rows, err := db.Query(`SELECT key_name, backend, model, COUNT(*) FROM requests WHERE model <> '' GROUP BY key_name, backend, model ORDER BY MAX(time) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]keyUse{}
	for rows.Next() {
		var key, backend, model string
		var n int
		if err := rows.Scan(&key, &backend, &model, &n); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(model, backend+"/") {
			model = backend + "/" + strings.TrimPrefix(model, config.ProviderOf(backend)+"/")
		}
		u := out[key]
		u.models, u.requests = append(u.models, model), u.requests+n
		out[key] = u
	}
	return out, rows.Err()
}

// projectFiles mark the folder of a project.
var projectFiles = []string{".git", "package.json", "go.mod", "pyproject.toml", "requirements.txt", "composer.json", "Gemfile", "Cargo.toml",
	"pom.xml", "build.gradle", "build.gradle.kts", "deno.json", ".env"}

// projectRoot returns the project folder that holds dir, or "". The home folder is no project.
func projectRoot(dir string) string {
	home, _ := os.UserHomeDir()
	home = realPath(home)
	for d := realPath(dir); d != home && d != filepath.Dir(d); d = filepath.Dir(d) {
		for _, n := range projectFiles {
			if _, err := os.Lstat(filepath.Join(d, n)); err == nil {
				return d
			}
		}
	}
	return ""
}
