package session

import (
	"testing"

	"ttc/internal/jobs"
	"ttc/internal/llm"
)

func TestJobSequenceAcrossRuntimeChanges(t *testing.T) {
	r, _ := runtimeFixture(t, []llm.ScriptResponse{{Text: "ok"}, {Text: "ok"}})
	run := func() {
		t.Helper()
		if _, err := r.Run(&llm.Message{Type: llm.TypeUserInput, Content: "hello"}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(owner, want string) {
		t.Helper()
		if got := finishUnreadJob(t, r, owner, "shell"); got != want {
			t.Fatalf("got job %q, want %q", got, want)
		}
	}
	run()
	original := r.Current()
	check("main", "j-1")
	check("sub:test", "j-2")
	// A job publishes status entries, so redo before launching any new work.
	if _, err := r.Command("/undo"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ command, want string }{
		{"/redo", "j-3"}, {"/undo", "j-4"},
		{"/load " + original, "j-5"}, {"/load " + original, "j-6"},
	} {
		if _, err := r.Command(step.command); err != nil {
			t.Fatal(err)
		}
		check("main", step.want)
		if _, err := r.jobs().View("main", "j-1"); err != jobs.ErrNotFound {
			t.Fatalf("%s: prior handle not isolated: %v", step.command, err)
		}
	}
	if _, err := r.Command("/new"); err != nil {
		t.Fatal(err)
	}
	run()
	check("main", "j-1")
}
