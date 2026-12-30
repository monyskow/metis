package automation

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/metisrun"
	"github.com/monyskow/metis/internal/workspace"
)

// failureCommandLimit is the time limit of the failure command. It has to send a
// message, and the tasks do not wait for it.
const failureCommandLimit = 60 * time.Second

// failureStopLimit bounds the wait for the failure commands at a stop. One that
// runs is gone about 14 seconds after a stop at the latest, see
// metisrun.RunCommand. Only one that hangs in its start takes longer, for example
// because the disk of the automation folder does not answer.
const failureStopLimit = 20 * time.Second

// failureReporter runs the failure command for the tasks of one workspace, each
// time in a goroutine of its own, so that the tasks do not wait for it.
//
// A nil reporter is that of a configuration without the command. Its methods do
// nothing.
type failureReporter struct {
	// run runs the command for a failed run and returns what went wrong.
	run func(failed recordedRun) error
	// warnings is read by the scheduler, which prints them.
	warnings chan string
	running  sync.WaitGroup
	givenUp  chan struct{} // closed when nobody reads warnings any more
}

func newFailureReporter(run func(failed recordedRun) error) *failureReporter {
	return &failureReporter{run: run, warnings: make(chan string), givenUp: make(chan struct{})}
}

// report starts the command and does not wait for it.
func (r *failureReporter) report(failed recordedRun) {
	if r == nil {
		return
	}
	r.running.Go(func() {
		if err := r.run(failed); err != nil {
			select {
			case r.warnings <- fmt.Sprintf("%s: warning: failure command: %v", failed.entry.Task, err):
			case <-r.givenUp:
			}
		}
	})
}

// nextWarning returns the channel to read warnings from.
func (r *failureReporter) nextWarning() <-chan string {
	if r == nil {
		return nil
	}
	return r.warnings
}

// close waits for the commands that still run, but not longer than
// failureStopLimit, and passes the last warnings on to warn. The caller makes the
// commands end.
func (r *failureReporter) close(warn func(text string)) {
	if r == nil {
		return
	}
	go func() {
		r.running.Wait()
		close(r.warnings)
	}()
	limit := time.After(failureStopLimit)
	for {
		select {
		case text, open := <-r.warnings:
			if !open {
				return
			}
			warn(text)
		case <-limit:
			close(r.givenUp)
			warn(fmt.Sprintf("warning: a failure command did not end within %s and is left alone, it may still start or run", failureStopLimit))
			return
		}
	}
}

// runFailureCommand runs the failure command of the workspace for a failed run.
// It is ended after limit, and when ctx is cancelled, but both only once it has
// started: a start that hangs on a disk is waited for. Everything but a success is
// an error.
func runFailureCommand(ctx context.Context, ws Workspace, limit time.Duration, failed recordedRun) error {
	output := &runOutput{}
	result, err := metisrun.RunCommand(ctx, metisrun.CommandOptions{
		Command: ws.OnFailure, Dir: ws.AutomationDir, Env: failureEnv(ws, failed),
		Timeout: limit, Output: output,
	})
	if result.State == "" || result.State == metisrun.StateOK {
		return err
	}
	text := endedRun{result: result}.describe()
	if line := output.lastLine(); line != "" {
		text += ", last line: " + line
	}
	return errors.Join(errors.New(text), err)
}

// failureEnv returns what the failure command learns about a failed run. These
// names are an interface for the scripts of the users, see docs/automation.md.
func failureEnv(ws Workspace, failed recordedRun) []string {
	log := ""
	if failed.runID != "" {
		log = filepath.Join(ws.Path, workspace.LogsDir, failed.runID+".log")
	}
	return []string{
		"METIS_WORKSPACE=" + ws.Name,
		"METIS_TASK=" + failed.entry.Task,
		"METIS_RESULT=" + string(failed.entry.Result),
		"METIS_PLANNED=" + failed.entry.Planned.Format(time.RFC3339),
		"METIS_ATTEMPT=" + strconv.Itoa(failed.entry.Attempt),
		"METIS_LOG=" + log,
	}
}
