// Package proc runs one backend CLI process in its own process group and ends it on cancel, time
// limit, idle limit, or a stop request (FR-013.1, FR-013.3, FR-013.6). The codex, agy,
// and opencode backends use it. The claude runner keeps its own copy of this lifecycle from v1.
package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modeltap/internal/runner"
	"modeltap/internal/streamjson"
	"modeltap/internal/sys"
)

// Errors that end a run early. They are the errors of the claude runner, so that the server maps
// every backend the same way.
var (
	ErrTimeout  = runner.ErrTimeout
	ErrIdle     = runner.ErrIdle
	ErrCanceled = runner.ErrCanceled
)

// Spec is one process.
type Spec struct {
	Path        string
	Args        []string
	Dir         string // working folder
	Env         []string
	RunDir      string // gets the pgid file (FR-013.4)
	Timeout     time.Duration
	Idle        time.Duration // 0: no idle limit
	CancelGrace time.Duration
}

// Result describes how the process ended.
type Result struct {
	ExitCode int // -1 when a signal ended it
	Stderr   string
	Duration time.Duration
}

// Proc is a started process.
type Proc struct {
	Stdin  io.WriteCloser
	Stdout io.Reader

	cmd      *exec.Cmd
	run      *sys.Run
	start    time.Time
	errTail  *tail
	lastLine atomic.Int64
	stop     chan error
	done     chan struct{}
	reason   atomic.Value // error
	grace    time.Duration
}

// Start starts the process in a new process group and watches it.
func Start(ctx context.Context, s Spec) (*Proc, error) {
	if s.CancelGrace <= 0 {
		s.CancelGrace = 3 * time.Second
	}
	cmd := exec.Command(s.Path, s.Args...)
	cmd.Dir = s.Dir
	cmd.Env = s.Env
	p := &Proc{cmd: cmd, errTail: &tail{max: 4096}, stop: make(chan error, 1), done: make(chan struct{}), grace: s.CancelGrace}
	cmd.Stderr = p.errTail
	var err error
	if p.Stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	p.start = time.Now()
	if p.run, err = sys.Start(cmd); err != nil {
		return nil, fmt.Errorf("start %s: %w", filepath.Base(s.Path), err)
	}
	p.Stdout = p.run.Stdout
	if s.RunDir != "" {
		WriteFile(filepath.Join(s.RunDir, "pgid"), []byte(strconv.Itoa(p.run.Group.ID())))
	}
	p.lastLine.Store(time.Now().UnixNano())
	go func() {
		defer close(p.done)
		p.watch(ctx, s)
	}()
	return p, nil
}

// Touch records output, which resets the idle limit.
func (p *Proc) Touch() { p.lastLine.Store(time.Now().UnixNano()) }

// Stop ends the run with the reason. Only the first reason counts.
func (p *Proc) Stop(err error) {
	select {
	case p.stop <- err:
	default:
	}
}

// Kill ends the process group at once, unless the process has ended. A run whose reply is complete
// uses it, because it has nothing left to save.
func (p *Proc) Kill() {
	select {
	case <-p.run.Ended:
	default:
		p.run.Group.Kill()
	}
}

// Wait waits for the process, ends what is left in its group, and returns the result and the
// reason that ended the run early, or nil.
func (p *Proc) Wait() (Result, error) {
	<-p.run.Ended
	<-p.done
	p.run.Group.Kill() // NFR-002, NFR-010.2
	p.run.Close()
	res := Result{ExitCode: p.cmd.ProcessState.ExitCode(), Stderr: p.errTail.String(), Duration: time.Since(p.start)}
	if v := p.reason.Load(); v != nil {
		return res, v.(error)
	}
	return res, nil
}

func (p *Proc) watch(ctx context.Context, s Spec) {
	total := time.NewTimer(s.Timeout)
	defer total.Stop()
	tick := time.Hour
	if s.Idle > 0 {
		tick = min(max(s.Idle/10, 10*time.Millisecond), time.Second)
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var why error
	for why == nil {
		select {
		case <-p.run.Ended:
			return
		case <-ctx.Done():
			why = ErrCanceled
		case <-total.C:
			why = ErrTimeout
		case err := <-p.stop:
			why = err
		case <-ticker.C:
			if s.Idle > 0 && time.Since(time.Unix(0, p.lastLine.Load())) > s.Idle {
				why = ErrIdle
			}
		}
	}
	p.reason.Store(why)
	p.run.End(p.grace)
}

// ReadLines sends the lines of r to the channel, then closes it. A line past the limit stops the
// run with ErrLineTooLong (FR-012.9).
func ReadLines(r io.Reader, max int, p *Proc) <-chan []byte {
	ch := make(chan []byte, 64)
	go func() {
		defer close(ch)
		dec := streamjson.NewDecoder(r, max)
		for {
			line, err := dec.ReadLine()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					p.Stop(err)
					io.Copy(io.Discard, r)
				}
				return
			}
			p.Touch()
			ch <- append([]byte(nil), line...)
		}
	}()
	return ch
}

type tail struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// WriteFile creates a new file with mode 0600 (FR-004.3).
func WriteFile(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ownFolder checks that no other user made or can change the folder of the run folders. The temporary folder of a
// Linux system is shared, so another user could have made it first (FR-004.3).
func ownFolder(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || !sys.Mine(st) {
		return fmt.Errorf("the folder %s for the runs is a link or belongs to another user. Remove it", dir)
	}
	if !sys.OnlyOwner(st) {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// MakeRunDir creates a new empty run folder with mode 0700 (FR-004.3).
func MakeRunDir(parent, id string) (string, error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	if err := ownFolder(parent); err != nil {
		return "", err
	}
	dir := filepath.Join(parent, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// CleanStale ends the process groups of the run folders in parent that an earlier modeltap process
// left, and deletes the folders (FR-013.4). A group counts only when one of its processes has the
// run folder path on its command line, so a reused group ID of another program is safe.
func CleanStale(parent string, log *slog.Logger) int {
	if ownFolder(parent) != nil {
		return 0
	}
	ents, err := os.ReadDir(parent)
	if err != nil {
		return 0
	}
	ended := 0
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(parent, e.Name())
		if b, err := os.ReadFile(filepath.Join(dir, "pgid")); err == nil {
			if pgid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && sys.KillStale(pgid, dir+string(filepath.Separator)) {
				ended++
				if log != nil {
					log.Warn("ended a run process from an earlier modeltap process", "pgid", pgid, "run", e.Name())
				}
			}
		}
		os.RemoveAll(dir)
	}
	return ended
}

// IsStop reports whether err is one of the errors that end a run early.
func IsStop(err error) bool {
	return errors.Is(err, ErrTimeout) || errors.Is(err, ErrIdle) || errors.Is(err, ErrCanceled)
}
