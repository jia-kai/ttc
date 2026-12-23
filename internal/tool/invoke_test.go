package tool

import (
	"context"
	"testing"

	"ttc/internal/jobs"
)

func TestInvokeLiveJobReceiptWithoutProjector(t *testing.T) {
	r := NewRegistry()
	receipt := &jobs.Receipt{}
	output := Output{JobReceipt: receipt}
	var runErr error
	Register(r, "read_job", "", nil, nil, func(struct{}) error { return nil },
		func(context.Context, Execution, struct{}) (any, error) {
			return output, runErr
		})
	live := r.Invoke(t.Context(), Execution{}, "read_job", []byte(`{}`))
	if live.JobReceipt != receipt || live.ProjectedText() != `{"ok":true}` {
		t.Fatalf("unexpected live record: %+v", live)
	}
	version, data, err := live.Encode()
	if err != nil {
		t.Fatal(err)
	}
	codec, _ := r.Get("read_job")
	replayed, err := codec.DecodeRecord(version, data)
	if err != nil || replayed.JobReceipt != nil {
		t.Fatalf("decoded receipt = %v, err = %v", replayed.JobReceipt, err)
	}
	runErr = Fail("execution_failed", "read failed")
	failed := r.Invoke(t.Context(), Execution{}, "read_job", []byte(`{}`))
	if failed.JobReceipt != nil {
		t.Fatal("failed call retained a receipt")
	}
	runErr = nil
	output.Value = map[string]bool{"ok": false}
	if r.Invoke(t.Context(), Execution{}, "read_job", []byte(`{}`)).JobReceipt != nil {
		t.Fatal("ok: false result retained a receipt")
	}
}
