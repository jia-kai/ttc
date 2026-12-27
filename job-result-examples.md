# Job results sent to the model: before and after

These examples compare TTC `4defd8cd` with the updated renderer using the same
synthetic job records. Blank lines before closing fences preserve trailing
newlines. Unchanged pairs appear once. Examples are independent; short IDs are
illustrative.

For previews, `stdout_truncated` and `stderr_truncated` mean incomplete output,
not necessarily capture loss. `preview_omitted_bytes` were retained when the
preview was made; `lost_prefix_bytes` were already gone. `*_delivery_truncated`
means the notice was shortened again for the model. In `job_read`, stream flags
instead report capture loss. Check `has_more` for pagination.

## Foreground

BEFORE

```text
job_id: j-1
kind: shell
status: completed
exit_code: 0
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: false
stdout (5 bytes):
PASS

stderr (0 bytes):

```

AFTER

```text
job_id: j-1
status: completed, already_marked_read
exit_code: 0
stdout (5 bytes):
PASS

```

## No output

BEFORE

```text
job_id: j-2
kind: shell
status: completed
exit_code: 0
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-2
status: completed, already_marked_read
exit_code: 0
```

## Nonzero exit

BEFORE

```text
job_id: j-3
kind: shell
status: completed
exit_code: 2
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: false
stdout (0 bytes):

stderr (13 bytes):
missing file

```

AFTER

```text
job_id: j-3
status: completed, already_marked_read
exit_code: 2
stderr (13 bytes):
missing file

```

## Clipped stdout

BEFORE

```text
job_id: j-4
kind: shell
status: completed
exit_code: 0
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: true
stdout_selection:  preview_omitted_bytes: 90  tail_bytes: 5
stdout (5 shown, 95 raw bytes):
done

stderr (0 bytes):

```

AFTER

```text
job_id: j-4
status: completed, stdout_truncated
exit_code: 0
stdout_selection:  preview_omitted_bytes: 90  tail_bytes: 5
stdout (5 shown, 95 raw bytes):
done

```

## Clipped stderr

BEFORE

```text
job_id: j-5
kind: shell
status: completed
exit_code: 1
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: true
stdout (0 bytes):

stderr_selection:  preview_omitted_bytes: 70  tail_bytes: 6
stderr (6 shown, 76 raw bytes):
error

```

AFTER

```text
job_id: j-5
status: completed, stderr_truncated
exit_code: 1
stderr_selection:  preview_omitted_bytes: 70  tail_bytes: 6
stderr (6 shown, 76 raw bytes):
error

```

## Both clipped

BEFORE

```text
job_id: j-6
kind: shell
status: completed
exit_code: 0
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: true
stdout_selection:  preview_omitted_bytes: 90  tail_bytes: 5
stdout (5 shown, 95 raw bytes):
done

stderr_selection:  preview_omitted_bytes: 70  tail_bytes: 5
stderr (5 shown, 75 raw bytes):
warn

```

AFTER

```text
job_id: j-6
status: completed, stdout_truncated, stderr_truncated
exit_code: 0
stdout_selection:  preview_omitted_bytes: 90  tail_bytes: 5
stdout (5 shown, 95 raw bytes):
done

stderr_selection:  preview_omitted_bytes: 70  tail_bytes: 5
stderr (5 shown, 75 raw bytes):
warn

```

## Lost prefix

BEFORE

```text
job_id: j-7
kind: shell
status: completed
exit_code: 0
timeout_seconds: 3600
max_fg_wait_seconds: 10
truncated: true
stdout_selection:  lost_prefix_bytes: 4096
stdout (5 shown, 4101 raw bytes):
tail

stderr (0 bytes):

```

AFTER

```text
job_id: j-7
status: completed, stdout_truncated
exit_code: 0
stdout_selection:  lost_prefix_bytes: 4096
stdout (5 shown, 4101 raw bytes):
tail

```

## Cleaning error

BEFORE

```text
job_id: j-c
kind: shell
status: completed
exit_code: 0
truncated: true
stdout_selection:  cleaning_error: "missing terminal context"
stdout (0 filtered, 9 raw bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-c
status: completed, stdout_truncated
exit_code: 0
stdout_selection:  cleaning_error: "missing terminal context"
stdout (0 filtered, 9 raw bytes):

```

## Recording error

BEFORE

```text
job_id: j-r
kind: shell
status: completed
exit_code: 0
record_dir: /tmp/build
record_error: disk full
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-r
status: completed
exit_code: 0
record_dir: /tmp/build
record_error: disk full
```

## Deadline

BEFORE

```text
job_id: j-d
kind: shell
status: cancelled
signal: killed
cancellation_reason: execution_deadline
timeout_seconds: 3
max_fg_wait_seconds: 10
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-d
status: cancelled, already_marked_read
signal: killed
cancellation_reason: execution_deadline
```

## LSP launch

BEFORE

```text
job_id: j-l
kind: lsp
status: running
background: true
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-l
kind: lsp
status: running  *background*
```

## Background

BEFORE

```text
job_id: j-8
kind: shell
status: running
background: true
timeout_seconds: 3600
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-8
status: running  *background*
```

## Promoted

BEFORE

```text
job_id: j-9
kind: shell
status: running
background: true
promoted: true
timeout_seconds: 3600
max_fg_wait_seconds: 2
truncated: false
stdout (9 bytes):
building

stderr (0 bytes):

```

AFTER

```text
job_id: j-9
status: running  *promoted_to_background*
stdout (9 bytes):
building

```

## job_list

BEFORE

```text
jobs: 2
job_id: j-8  kind: shell  status: running  label: "Shell command"
job_id: j-5  kind: shell  status: completed  label: "build"  *unread*  exit_code: 1
```

AFTER

```text
jobs: 2
job_id: j-8  kind: shell  status: running
job_id: j-5  kind: shell  status: completed  label: "build"  *unread*  exit_code: 1
```

## Watcher reattach · tmux_run_reattach

BEFORE

```text
job_id: j-w
kind: watch
status: running
background: true
record_dir: /tmp/build
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
job_id: j-w
kind: watch
status: running  *background*
record_dir: /tmp/build
```

## Watcher launch · tmux_run

BEFORE

```text
record_dir: /tmp/build
status: watching
job_id: j-w
watcher:
kind: watch
status: running
truncated: false
stdout (0 bytes):

stderr (0 bytes):

```

AFTER

```text
record_dir: /tmp/build
status: watching
job_id: j-w
watcher:
kind: watch
status: running  *background*
```

## job_exit · complete

BEFORE

```text
<runtime_notification>
exit_code: 0
job_id: j-1
kind: shell
label: j-1
status: completed
stderr: ""
stdout:
  payload_index: 0
truncated: false
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stdout
job_id: j-1
stream: stdout
>>>
PASS

<<</ttc>>>
```

AFTER

```text
<runtime_notification>
already_marked_read: true
exit_code: 0
job_id: j-1
kind: shell
status: completed
stdout:
  payload_index: 0
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stdout
job_id: j-1
stream: stdout
>>>
PASS

<<</ttc>>>
```

## job_exit · clipped stderr

BEFORE

```text
<runtime_notification>
exit_code: 1
job_id: j-5
kind: shell
label: j-5
status: completed
stderr:
  payload_index: 0
stderr_selection:
  preview_omitted_bytes: 70
  raw_bytes: 76
  shown_bytes: 6
  tail_bytes: 6
stdout: ""
truncated: true
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stderr
job_id: j-5
stream: stderr
>>>
error

<<</ttc>>>
```

AFTER

```text
<runtime_notification>
exit_code: 1
job_id: j-5
kind: shell
status: completed
stderr:
  payload_index: 0
stderr_selection:
  preview_omitted_bytes: 70
  raw_bytes: 76
  shown_bytes: 6
  tail_bytes: 6
stderr_truncated: true
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stderr
job_id: j-5
stream: stderr
>>>
error

<<</ttc>>>
```

## job_exit · both clipped

BEFORE

```text
<runtime_notification>
exit_code: 0
job_id: j-6
kind: shell
label: j-6
status: completed
stderr:
  payload_index: 1
stderr_selection:
  preview_omitted_bytes: 70
  raw_bytes: 75
  shown_bytes: 5
  tail_bytes: 5
stdout:
  payload_index: 0
stdout_selection:
  preview_omitted_bytes: 90
  raw_bytes: 95
  shown_bytes: 5
  tail_bytes: 5
truncated: true
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stdout
job_id: j-6
stream: stdout
>>>
done

<<</ttc>>>

<<<ttc:
kind: job_output
type: job_exit
field: stderr
job_id: j-6
stream: stderr
>>>
warn

<<</ttc>>>
```

AFTER

```text
<runtime_notification>
exit_code: 0
job_id: j-6
kind: shell
status: completed
stderr:
  payload_index: 1
stderr_selection:
  preview_omitted_bytes: 70
  raw_bytes: 75
  shown_bytes: 5
  tail_bytes: 5
stderr_truncated: true
stdout:
  payload_index: 0
stdout_selection:
  preview_omitted_bytes: 90
  raw_bytes: 95
  shown_bytes: 5
  tail_bytes: 5
stdout_truncated: true
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stdout
job_id: j-6
stream: stdout
>>>
done

<<</ttc>>>

<<<ttc:
kind: job_output
type: job_exit
field: stderr
job_id: j-6
stream: stderr
>>>
warn

<<</ttc>>>
```

## job_exit · delivery limit only

BEFORE

```text
<runtime_notification>
delivery_truncated: true
details: To recover omitted event details, use conversation_export and search for event_seq.
event_seq: 42
exit_code: 0
job_id: j-1
kind: shell
label: j-1
output_omitted: true
status: completed
stderr: ""
stdout:
  payload_index: 0
stdout_delivery_truncated: true
stdout_selection:
  raw_bytes: 10
  shown_bytes: 5
truncated: false
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stdout
job_id: j-1
stream: stdout
delivery_truncated: true
>>>
PASS

<<</ttc>>>
```

AFTER

```text
<runtime_notification>
delivery_truncated: true
details: To recover omitted event details, use conversation_export and search for event_seq.
event_seq: 42
exit_code: 0
job_id: j-1
kind: shell
output_omitted: true
status: completed
stdout:
  payload_index: 0
stdout_delivery_truncated: true
stdout_selection:
  raw_bytes: 10
  shown_bytes: 5
type: job_exit
</runtime_notification>

<<<ttc:
kind: job_output
type: job_exit
field: stdout
job_id: j-1
stream: stdout
delivery_truncated: true
>>>
PASS

<<</ttc>>>
```

## job_read · empty at EOF

BEFORE

```text
job_id: j-2
kind: shell
status: completed
exit_code: 0
stream: stdout
start_byte: 0
total_bytes: 0
has_more: false
truncated: false
output (0 bytes):

```

AFTER

```text
job_id: j-2
kind: shell
status: completed
exit_code: 0
stream: stdout
start_byte: 0  total_bytes: 0  has_more: false
```

## job_read · both

BEFORE

```text
job_id: j-9
kind: shell
status: running
stream: both
stdout:
start_byte: 4096
next_cursor: 4105
total_bytes: 4105
has_more: not_yet(job_running)
truncated: true
output (9 bytes):
building

stderr:
start_byte: 0
next_cursor: 5
total_bytes: 5
has_more: not_yet(job_running)
truncated: false
output (5 bytes):
warn

```

AFTER

```text
job_id: j-9
kind: shell
status: running
stream: both
stdout:
start_byte: 4096  next_cursor: 4105  total_bytes: 4105  has_more: not_yet(job_running)  *stdout_truncated*
output (9 bytes):
building

stderr:
start_byte: 0  next_cursor: 5  total_bytes: 5  has_more: not_yet(job_running)
output (5 bytes):
warn

```

## job_read · grep

BEFORE

```text
job_id: j-g
kind: grep
status: completed
stream: stdout
grep_origin:  source_job_id: j-b  stream: stderr  pattern: "error"  literal: false  case_sensitive: true
  start_byte: 4096  end_byte: 4172  match_count: 1  truncated: true
start_byte: 0
total_bytes: 6
has_more: false
truncated: true
output (6 bytes):
error

```

AFTER

```text
job_id: j-g
kind: grep
status: completed
stream: stdout
grep_origin:  source_job_id: j-b  stream: stderr  pattern: "error"  literal: false  case_sensitive: true
  start_byte: 4096  end_byte: 4172  match_count: 1  *stderr_truncated*
start_byte: 0  total_bytes: 6  has_more: false
output (6 bytes):
error

```

## job_mark_read

UNCHANGED

```text
marked_count: 2
```

## job_stop

UNCHANGED

```text
job_id: j-w
kind: watch
label: build
status: cancelled
Stopping this job stops observation only, not the tmux workload.
```

## tmux_run_stop

UNCHANGED

```text
record_dir: /tmp/build
status: signal_sent
The signal was sent; exit is not confirmed. Check the records for completion.
```
