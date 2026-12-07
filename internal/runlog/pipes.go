package runlog

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"ttc/internal/prompts"
)

// Pipes captures process output independently of exec.Cmd.Wait. In particular,
// a nonzero command exit cannot conceal an incomplete drain.
type Pipes struct {
	out, errout pipe
	done        chan error
}

type pipe struct {
	read, write *os.File
}

// AttachPipes installs stdout and stderr pipes before starting cmd.
// Call Close after a failed launch, or Start followed by Drain after success.
func AttachPipes(cmd *exec.Cmd) (*Pipes, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	s, v, err := os.Pipe()
	if err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, v
	return &Pipes{out: pipe{r, w}, errout: pipe{s, v}, done: make(chan error, 2)}, nil
}

// Close releases all descriptors when a command could not be started.
func (p *Pipes) Close() {
	_ = p.out.read.Close()
	_ = p.out.write.Close()
	_ = p.errout.read.Close()
	_ = p.errout.write.Close()
}

// Start closes the parent's write ends and starts draining both streams in
// parallel. Call only after cmd.Start succeeds.
func (p *Pipes) Start(stdout, stderr io.Writer) {
	_ = p.out.write.Close()
	_ = p.errout.write.Close()
	copyStream := func(dst io.Writer, src *os.File) {
		_, err := io.Copy(dst, src)
		_ = src.Close()
		p.done <- err
	}
	go copyStream(stdout, p.out.read)
	go copyStream(stderr, p.errout.read)
}

// Drain joins the copy workers after the direct command exits. If descendants
// keep a stream open past timeout, close the read ends and report incompleteness.
// A blocked sink can delay the join even after closing the pipes.
func (p *Pipes) Drain(timeout time.Duration) error {
	return p.DrainWithExtension(timeout, nil)
}

// DrainWithExtension also accepts an absolute deadline from the supervisor,
// so a planned shutdown can finish before inherited streams are closed.
func (p *Pipes) DrainWithExtension(timeout time.Duration, extend <-chan time.Time) error {
	started := time.Now()
	until := started.Add(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var err error
	deadline := timer.C
	for remaining := 2; remaining > 0; {
		select {
		case e := <-p.done:
			err = errors.Join(err, e)
			remaining--
		case later := <-extend:
			extend = nil
			if later.After(until) {
				until = later
				timer.Reset(time.Until(until))
			}
		case <-deadline:
			err = errors.Join(err, fmt.Errorf(prompts.RunLogDrainIncomplete, until.Sub(started)))
			_ = p.out.read.Close()
			_ = p.errout.read.Close()
			deadline = nil
			extend = nil
		}
	}
	return err
}
