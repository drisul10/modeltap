// Package worker does the parts of a request that a hostile input can keep busy for ever, or can crash: it
// reads the text of a PDF, and it checks values against a JSON schema. The libraries for both have no
// limits. So each job runs in a child process of modeltap, with a limit for its time, its memory, and its
// output, and a job that goes wrong ends only itself (FR-049.1).
//
// The child is the same program. The init function of this package sees the job in the environment, does
// it, and exits before the program starts. This works in a test binary too.
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"time"

	"modeltap/internal/sys"
)

const (
	jobVar    = "MODELTAP_INTERNAL_JOB"
	maxOutput = 16 << 20
	maxMemory = 512 << 20
	maxStack  = 64 << 20
)

// These are the time limits of the jobs. Tests make them shorter.
var (
	pdfTime    = 20 * time.Second
	schemaTime = 5 * time.Second
)

// ErrLimit means that the job passed a limit or crashed.
var ErrLimit = errors.New("the check passed its limit for time, memory, or output")

var jobs = map[string]func([]byte) (any, error){"pdf": pdfJob, "schema": schemaJob}

// places limits the child processes of each job that run at the same time.
var places = map[string]chan struct{}{"pdf": make(chan struct{}, 2), "schema": make(chan struct{}, 4)}

func init() {
	if name := os.Getenv(jobVar); name != "" {
		os.Exit(child(jobs[name], os.Stdin, os.Stdout))
	}
}

type reply struct {
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

// child does one job.
func child(job func([]byte) (any, error), in io.Reader, out io.Writer) int {
	if job == nil {
		return 2
	}
	debug.SetMaxStack(maxStack)
	go watchMemory()
	time.AfterFunc(pdfTime+10*time.Second, func() { os.Exit(3) }) // when modeltap itself is gone
	b, err := io.ReadAll(in)
	if err != nil {
		return 2
	}
	var r reply
	v, err := protect(job, b)
	if err != nil {
		r.Error = err.Error()
	} else if r.Result, err = json.Marshal(v); err != nil {
		return 2
	}
	b, _ = json.Marshal(r)
	if _, err := out.Write(b); err != nil {
		return 2
	}
	return 0
}

// protect turns a panic of a library into an error.
func protect(job func([]byte) (any, error), b []byte) (v any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	return job(b)
}

func watchMemory() {
	s := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	for {
		if metrics.Read(s); s[0].Value.Uint64()-s[1].Value.Uint64() > maxMemory {
			os.Exit(3)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// program is the path of the running program. On Linux this name also works after an update replaced the file.
func program() (string, error) {
	if runtime.GOOS == "linux" {
		return "/proc/self/exe", nil
	}
	return os.Executable()
}

// run does a job in a child process and reads its result into v.
func run(ctx context.Context, name string, limit time.Duration, in []byte, v any) error {
	exe, err := program()
	if err != nil {
		return err
	}
	select {
	case places[name] <- struct{}{}:
		defer func() { <-places[name] }()
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.Args = []string{"modeltap-" + name}
	cmd.Env = []string{jobVar + "=" + name}
	for _, k := range sys.NeededEnv {
		if val := os.Getenv(k); val != "" {
			cmd.Env = append(cmd.Env, k+"="+val)
		}
	}
	cmd.Stdin = bytes.NewReader(in)
	cmd.WaitDelay = time.Second
	sys.KillOnCancel(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	b, _ := io.ReadAll(io.LimitReader(stdout, maxOutput+1))
	if len(b) > maxOutput {
		cancel()
	}
	err = cmd.Wait()
	var r reply
	if err != nil || len(b) > maxOutput || json.Unmarshal(b, &r) != nil {
		return ErrLimit
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return json.Unmarshal(r.Result, v)
}
