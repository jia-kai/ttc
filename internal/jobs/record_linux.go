package jobs

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"time"

	"ttc/internal/capture"
	"ttc/internal/runlog"
)

type shellRecord struct {
	dir      string
	pipes    *runlog.Pipes
	recorder *runlog.Recorder
}

type recordLogs struct {
	stdout, stderr capture.FileLog
}

func prepareShellRecord(cmd *exec.Cmd, j *job) (*shellRecord, error) {
	pipes, err := runlog.AttachPipes(cmd)
	if err != nil {
		return nil, err
	}
	recorder, err := runlog.Create(j.view.RecordDir)
	if err != nil {
		pipes.Close()
		return nil, err
	}
	record := &shellRecord{dir: j.view.RecordDir, pipes: pipes, recorder: recorder}
	j.recordLogs = new(recordLogs)
	for _, name := range []string{runlog.Stdout, runlog.Stderr} {
		file, err := j.recordLog(name).Open(filepath.Join(record.dir, name))
		if err != nil {
			return record, err
		}
		if err := file.Close(); err != nil {
			return record, err
		}
	}
	return record, nil
}

func (j *job) recordLog(stream string) *capture.FileLog {
	if stream == runlog.Stderr {
		return &j.recordLogs.stderr
	}
	return &j.recordLogs.stdout
}

func (j *job) recordTail(ctx context.Context, dir, stream string, limit int) (text string, omitted bool, err error) {
	file, err := j.recordLog(stream).Open(filepath.Join(dir, stream))
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	text, err = file.TailView(ctx, 0, limit, j.output == nil || capture.StripEnabled(j.output.StripANSI))
	return text, file.Size() > int64(limit), err
}

func (r *shellRecord) start() {
	out, errout := r.recorder.Writers(nil, nil)
	r.pipes.Start(out, errout)
}

type recordedPreview struct {
	stdout, stderr capture.Selection
}

func (p recordedPreview) apply(view Snapshot) Snapshot {
	view.Stdout, view.Stderr = p.stdout.Output, p.stderr.Output
	view.StdoutSelection, view.StderrSelection = &p.stdout, &p.stderr
	view.StdoutTruncated = p.stdout.OmittedBytes > 0 || p.stdout.CleaningError != ""
	view.Truncated = view.StdoutTruncated || p.stderr.OmittedBytes > 0 || p.stderr.CleaningError != ""
	return view
}

func (j *job) recordTailOptions(limit int) capture.OutputOptions {
	options := capture.OutputOptions{Mode: "tail", Bytes: limit}
	if j.output != nil {
		options.StripANSI = j.output.StripANSI
	}
	return options
}

func (j *job) selectRecordOutput(ctx context.Context, dir string, options capture.OutputOptions) recordedPreview {
	stdout, outErr := j.recordLog(runlog.Stdout).Open(filepath.Join(dir, runlog.Stdout))
	if stdout != nil {
		defer stdout.Close()
	}
	stderr, errErr := j.recordLog(runlog.Stderr).Open(filepath.Join(dir, runlog.Stderr))
	if stderr != nil {
		defer stderr.Close()
	}
	a, b := capture.SelectFileOutput(ctx, stdout, stderr, options)
	if outErr != nil {
		a.CleaningError = outErr.Error()
	}
	if errErr != nil {
		b.CleaningError = errErr.Error()
	}
	return recordedPreview{stdout: a, stderr: b}
}

func (r *shellRecord) launchFailed(view Snapshot, launchErr error) error {
	r.pipes.Close()
	err := r.recorder.Finish()
	view.Status = "failed"
	view.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return errors.Join(err, r.writeCompletion(view, errors.Join(launchErr, err)))
}

func (r *shellRecord) publish(view Snapshot, recordErr error) string {
	if err := errors.Join(recordErr, r.writeCompletion(view, recordErr)); err != nil {
		return err.Error()
	}
	return ""
}

func (r *shellRecord) writeCompletion(v Snapshot, recordErr error) error {
	completion := struct {
		ID                 string `json:"id"`
		Status             string `json:"status"`
		ExitCode           *int   `json:"exit_code,omitempty"`
		Signal             string `json:"signal,omitempty"`
		CancellationReason string `json:"cancellation_reason,omitempty"`
		FinishedAt         string `json:"finished_at"`
		Error              string `json:"error,omitempty"`
	}{ID: v.ID, Status: v.Status, ExitCode: v.ExitCode, Signal: v.Signal, CancellationReason: v.CancellationReason, FinishedAt: v.FinishedAt}
	if recordErr != nil {
		completion.Error = recordErr.Error()
	}
	return runlog.AtomicJSON(r.dir, runlog.CompletionFile, completion)
}
