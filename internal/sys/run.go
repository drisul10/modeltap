package sys

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// drain is how long the output of an ended process stays open for the reader.
const drain = 2 * time.Second

// Run is a started process of a run.
type Run struct {
	Stdout io.Reader
	Group  *Group
	Ended  chan struct{} // closes when the process has ended. cmd.ProcessState is then set
	pipe   *os.File
}

// output is the standard output of a run. After the end of the process, a read waits only for the drain time.
type output struct {
	pipe  *os.File
	ended <-chan struct{}
	last  time.Time // the end of the drain time
}

func (o *output) Read(b []byte) (int, error) {
	select {
	case <-o.ended: // the time counts once, also when a process that left the group goes on writing
		if o.last.IsZero() {
			o.last = time.Now().Add(drain)
		}
		o.pipe.SetReadDeadline(o.last)
	default:
	}
	n, err := o.pipe.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = io.EOF
	}
	return n, err
}

// Start starts cmd in its own group, with a pipe for its standard output. When the process ends, what is left
// in its group ends too. Stdout ends a short time later at the latest, also when a process that left the
// group still holds the pipe, so that no run keeps its slot after its end (NFR-002).
func Start(cmd *exec.Cmd) (*Run, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout = w
	cmd.WaitDelay = drain // the same for standard error
	prepare(cmd)
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		return nil, err
	}
	run := &Run{Group: track(cmd), Ended: make(chan struct{}), pipe: r}
	run.Stdout = &output{pipe: r, ended: run.Ended}
	go func() {
		cmd.Wait()
		run.Group.Kill() // before Ended closes, because Close after that ends the use of the group
		close(run.Ended)
		r.SetReadDeadline(time.Now().Add(drain)) // for a read that already waits
	}()
	return run, nil
}

// Close frees what the run holds, after its end.
func (r *Run) Close() {
	r.Group.Close()
	r.pipe.Close()
}

// End ends the run early: SIGINT to the process, SIGTERM to its group after the grace time, and SIGKILL after a
// second grace time (FR-013.1). The processes that left the group end too.
func (r *Run) End(grace time.Duration) {
	select {
	case <-r.Ended:
		return // Start has ended the rest of the group
	default:
	}
	r.Group.mark()
	r.Group.interrupt()
	for _, next := range []func(){r.Group.terminate, r.Group.mark} {
		select {
		case <-r.Ended:
			r.Group.Kill()
			return
		case <-time.After(grace):
		}
		next()
	}
	r.Group.Kill()
}
