package jobs

import (
	"context"
	"io"
	"strings"

	"ttc/internal/capture"
	"ttc/internal/prompts"
	"ttc/internal/watchrun"
)

// StartWatch observes an external wrapper using ordinary job ownership and
// notification machinery. Stop and Close cancel observation only; they never
// signal the wrapper or its workload. Output is read from the durable logs.
// label is normalized and bounded to 80 code points; its fallback
// is "External run". Inspect and detailed metadata retain the exact recorded argv.
// output selects cleaned or raw model views without changing externally owned
// record files. ReadOptions can override the view per page.
func (m *Manager) StartWatch(owner, dir string, label string, output capture.OutputOptions) (string, error) {
	identity, err := watchrun.ReadIdentity(dir)
	if err != nil {
		return "", err
	}
	command := watchCommand(identity.Command)
	logs := new(recordLogs)
	options := TaskOptions{Kind: "watch", Label: label, defaultLabel: prompts.JobLabelWatch, command: command, Background: true, recordDir: dir, recordLogs: logs, Inspector: func(Snapshot) InspectionSpec {
		return InspectionSpec{Fields: []InspectionField{{Name: "Record dir", Value: dir}, {Name: "Command", Value: command, Language: "sh"}}, Streams: defaultInspectionStreams(false)}
	}}
	options.Output = &output
	return m.StartTask(owner, options, func(ctx context.Context, _, _ io.Writer) (TaskResult, error) {
		completion, err := watchrun.Observe(ctx, dir, identity, logs.stdout.Source(), logs.stderr.Source())
		result := TaskResult{}
		if completion.ID != "" {
			code := completion.ExitCode
			result.ExitCode = &code
			result.Signal = completion.Signal
		}
		return result, err
	})
}

// watchCommand preserves recorded argv boundaries in a shell-readable display.
func watchCommand(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = arg
		if arg == "" || strings.ContainsFunc(arg, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
		}) {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
		}
	}
	return strings.Join(quoted, " ")
}
