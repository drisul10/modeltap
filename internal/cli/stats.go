package cli

import (
	"bufio"
	"database/sql"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"text/tabwriter"
	"time"

	"modeltap/internal/store"
)

// statRow is one request log row as stats and logs read it.
type statRow struct {
	t                               time.Time
	id, key, mode, model, errType   string
	backend                         string
	status                          int
	in, out, cacheCreate, cacheRead int64
	cost                            float64
	ttfb, dur                       int64
}

func readRows(db *sql.DB, since time.Time, key string) ([]statRow, error) {
	q := `SELECT time, id, key_name, mode, backend, model, status, error_type, input_tokens, output_tokens, cache_creation_tokens,
		cache_read_tokens, cost_usd, ttfb_ms, duration_ms FROM requests WHERE time >= ?`
	args := []any{since.UTC().Format(time.RFC3339Nano)}
	if key != "" {
		q += ` AND key_name = ?`
		args = append(args, key)
	}
	rows, err := db.Query(q+` ORDER BY time`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []statRow
	for rows.Next() {
		var r statRow
		var ts string
		if err := rows.Scan(&ts, &r.id, &r.key, &r.mode, &r.backend, &r.model, &r.status, &r.errType, &r.in, &r.out, &r.cacheCreate, &r.cacheRead, &r.cost, &r.ttfb, &r.dur); err != nil {
			return nil, err
		}
		r.t, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, r)
	}
	return out, rows.Err()
}

// percentile is the nearest-rank percentile of sorted values, or 0 for none.
func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

type group struct {
	day, key, model string
	reqs, ok        int
	in, out         int64
	cost            float64
	ttfb, dur       []int64
}

func (g *group) add(r statRow) {
	g.reqs++
	g.in += r.in + r.cacheCreate + r.cacheRead
	g.out += r.out
	g.cost += r.cost
	if r.status == 200 {
		g.ok++
		g.ttfb = append(g.ttfb, r.ttfb)
		g.dur = append(g.dur, r.dur)
	}
}

func secs(ms int64) string { return fmt.Sprintf("%.1fs", float64(ms)/1000) }

func (g *group) print(tw *tabwriter.Writer) {
	sort.Slice(g.ttfb, func(i, j int) bool { return g.ttfb[i] < g.ttfb[j] })
	sort.Slice(g.dur, func(i, j int) bool { return g.dur[i] < g.dur[j] })
	rate := 0.0
	if g.reqs > 0 {
		rate = 100 * float64(g.ok) / float64(g.reqs)
	}
	fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%.1f%%\t%d\t%d\t%d\t%.4f\t%s\t%s\t%s\t%s\n", g.day, g.key, plain(g.model), g.reqs, rate, g.reqs-g.ok, g.in, g.out, g.cost,
		secs(percentile(g.ttfb, 50)), secs(percentile(g.ttfb, 95)), secs(percentile(g.dur, 50)), secs(percentile(g.dur, 95)))
}

// printBackend prints the group of one backend, whose name is in day.
func (g *group) printBackend(tw *tabwriter.Writer) {
	sort.Slice(g.ttfb, func(i, j int) bool { return g.ttfb[i] < g.ttfb[j] })
	sort.Slice(g.dur, func(i, j int) bool { return g.dur[i] < g.dur[j] })
	rate := 0.0
	if g.reqs > 0 {
		rate = 100 * float64(g.ok) / float64(g.reqs)
	}
	fmt.Fprintf(tw, "%s\t%d\t%.1f%%\t%d\t%d\t%d\t%.4f\t%s\t%s\t%s\t%s\n", plain(g.day), g.reqs, rate, g.reqs-g.ok, g.in, g.out, g.cost,
		secs(percentile(g.ttfb, 50)), secs(percentile(g.ttfb, 95)), secs(percentile(g.dur, 50)), secs(percentile(g.dur, 95)))
}

// parseSince reads a local date, YYYY-MM-DD.
func parseSince(s string) (time.Time, error) {
	t, err := time.ParseInLocation(time.DateOnly, s, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("--since needs a date such as 2026-12-01, not %q", s)
	}
	return t, nil
}

func (a *app) openDB() (*sql.DB, error) {
	c, err := a.load()
	if err != nil {
		return nil, err
	}
	return store.Open(c.DBPath())
}

// stats shows requests, success rate, errors, tokens, cost, and p50 and p95 of the time to first byte
// and the duration, per day, key, and model, for the last 7 days or from --since (FR-019.1, FR-019.2).
// Input tokens count input plus cache creation plus cache read. Times count successful requests only.
func (a *app) stats(args []string) int {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	sinceS := fs.String("since", "", "first local date, YYYY-MM-DD (default: 6 days before today)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	now := time.Now()
	since := time.Date(now.Year(), now.Month(), now.Day()-6, 0, 0, 0, 0, time.Local)
	if *sinceS != "" {
		var err error
		if since, err = parseSince(*sinceS); err != nil {
			return a.fail(err)
		}
	}
	db, err := a.openDB()
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	rows, err := readRows(db, since, "")
	if err != nil {
		return a.fail(err)
	}
	fmt.Fprintf(a.stdout, "Requests since %s\n\n", since.Format(time.DateOnly))
	if len(rows) == 0 {
		fmt.Fprintln(a.stdout, "No requests.")
		return 0
	}
	groups := map[string]*group{}
	var order []string
	total := &group{day: "TOTAL", key: "", model: ""}
	for _, r := range rows {
		day := r.t.Local().Format(time.DateOnly)
		id := day + "\x00" + r.key + "\x00" + r.model
		g, ok := groups[id]
		if !ok {
			g = &group{day: day, key: r.key, model: r.model}
			groups[id] = g
			order = append(order, id)
		}
		g.add(r)
		total.add(r)
	}
	sort.Strings(order)
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DAY\tKEY\tMODEL\tREQUESTS\tSUCCESS\tERRORS\tIN TOKENS\tOUT TOKENS\tCOST USD\tTTFB P50\tTTFB P95\tTIME P50\tTIME P95")
	for _, id := range order {
		groups[id].print(tw)
	}
	total.print(tw)
	tw.Flush()
	// FR-025.4: the same values per backend.
	backends := map[string]*group{}
	var border []string
	for _, r := range rows {
		b := or(r.backend, "-")
		g, ok := backends[b]
		if !ok {
			g = &group{day: b}
			backends[b] = g
			border = append(border, b)
		}
		g.add(r)
	}
	sort.Strings(border)
	fmt.Fprintln(a.stdout)
	tw = tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BACKEND\tREQUESTS\tSUCCESS\tERRORS\tIN TOKENS\tOUT TOKENS\tCOST USD\tTTFB P50\tTTFB P95\tTIME P50\tTIME P95")
	for _, b := range border {
		backends[b].printBackend(tw)
	}
	tw.Flush()
	fmt.Fprintln(a.stdout, "\nCost is the estimate of Claude Code (FR-020.2) or OpenCode (FR-037.10). codex and agy report no cost (FR-030.4). Times count successful requests.")
	return 0
}

// logs prints the request log, or with --process the end of the process log.
func (a *app) logs(args []string) int {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	n := fs.Int("n", 50, "number of rows or lines")
	sinceS := fs.String("since", "", "first local date, YYYY-MM-DD")
	key := fs.String("key", "", "only this key")
	process := fs.Bool("process", false, "print the end of the process log instead")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *process {
		c, err := a.load()
		if err != nil {
			return a.fail(err)
		}
		return a.tailFile(filepath.Join(c.LogDir(), "modeltap.log"), *n)
	}
	since := time.Time{}
	if *sinceS != "" {
		var err error
		if since, err = parseSince(*sinceS); err != nil {
			return a.fail(err)
		}
	}
	db, err := a.openDB()
	if err != nil {
		return a.fail(err)
	}
	defer db.Close()
	rows, err := readRows(db, since, *key)
	if err != nil {
		return a.fail(err)
	}
	if len(rows) > *n {
		rows = rows[len(rows)-*n:]
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tID\tKEY\tMODE\tBACKEND\tMODEL\tSTATUS\tERROR\tIN\tOUT\tCOST USD\tTIME")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%d\t%d\t%.4f\t%s\n", r.t.Local().Format(time.DateTime), r.id, r.key, r.mode, or(plain(r.backend), "-"), plain(r.model), r.status,
			or(r.errType, "-"), r.in+r.cacheCreate+r.cacheRead, r.out, r.cost, secs(r.dur))
	}
	tw.Flush()
	return 0
}

func (a *app) tailFile(path string, n int) int {
	f, err := os.Open(path)
	if err != nil {
		return a.fail(err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	for _, l := range lines {
		fmt.Fprintln(a.stdout, clean(l))
	}
	return 0
}
