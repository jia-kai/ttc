package tool

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"ttc/internal/jobs"
	"ttc/internal/prompts"
)

// ChildView describes one durable coding context. Peers see only ID.
type ChildView struct {
	ID               string `json:"child_id"`
	Independent      bool   `json:"independent,omitempty"`
	Easy             bool   `json:"easy,omitempty"`    // Creation-time routing request, including fallback.
	ChildState       string `json:"child_state"`       // Running or idle, regardless of cache residency.
	AssignmentStatus string `json:"assignment_status"` // Current or latest assignment outcome.
	TurnID           string `json:"child_turn_id"`
	JobID            string `json:"job_id"`
}

// SplitChildViews separates visible peer IDs from the caller's full inventory.
// The caller supplies an already permission-filtered snapshot.
func SplitChildViews(actor string, views []ChildView) (children []ChildView, siblings []string) {
	siblings = []string{}
	if actor == "main" {
		return views, siblings
	}
	children = []ChildView{}
	for _, v := range views {
		if v.ID == actor {
			children = append(children, v)
		} else {
			siblings = append(siblings, v.ID)
		}
	}
	return children, siblings
}

// ChildController supplies optional coding-child ownership to job tools.
type ChildController interface {
	ChildViews(string) []ChildView
	StopChild(context.Context, string, string) (any, error)
}

func jobIDsProperty() map[string]any {
	return map[string]any{"type": "array", "items": Property("string"), "minItems": 1}
}

func jobIDSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

func addJobList(r *Registry, m *jobs.Manager, children ChildController) {
	type list struct {
		JobIDs  []string `json:"job_ids,omitempty"`
		Kind    string   `json:"kind,omitempty"`
		State   string   `json:"state,omitempty"`
		Details bool     `json:"details,omitempty"`
	}
	jobKinds := []string{"shell", "lsp", "subagent", "btw", "watch", "grep", "list"}
	jobStates := jobs.ListStates()
	Register(r, "job_list", prompts.ToolDescription("job_list"), map[string]any{
		"job_ids": jobIDsProperty(),
		"kind":    Property("string", jobKinds...),
		"state":   Property("string", jobStates...),
		"details": Property("boolean"),
	}, nil, func(a list) error {
		if a.Kind != "" && !slices.Contains(jobKinds, a.Kind) {
			return errors.New(prompts.ToolJobListKind)
		}
		if a.State != "" && !slices.Contains(jobStates, a.State) {
			return errors.New(prompts.ToolJobListState)
		}
		if a.JobIDs != nil && len(a.JobIDs) == 0 {
			return errors.New(prompts.ToolJobListEmpty)
		}
		return nil
	}, func(ctx context.Context, x Execution, a list) (any, error) {
		opts := jobs.ListOptions{Kind: a.Kind, Details: a.Details, State: a.State}
		if a.JobIDs != nil {
			opts.IDs = jobIDSet(a.JobIDs)
		}
		listed, err := m.ListJobs(ctx, x.Actor, opts)
		if err != nil {
			return nil, jobToolError(err)
		}
		result := map[string]any{"jobs": listed.Jobs}
		if listed.OmittedCount > 0 {
			result["omitted_count"] = listed.OmittedCount
			result["list_job_id"] = listed.ListJobID
		}
		if children != nil && (a.Kind == "" || a.Kind == "subagent") {
			inventory, siblings := SplitChildViews(x.Actor, children.ChildViews(x.Actor))
			if x.Actor != "main" && opts.IDs == nil && opts.EffectiveState() != "unread" {
				result["siblings"] = siblings
			}
			views := []ChildView{}
			for _, child := range inventory {
				if _, selected := opts.IDs[child.JobID]; opts.IDs != nil && !selected {
					continue
				}
				var include bool
				switch opts.EffectiveState() {
				case "all":
					include = true
				case "running":
					include = child.ChildState == "running"
				case "unread":
					include = listed.HasUnreadAssignment(child.JobID)
				}
				if include {
					views = append(views, child)
				}
			}
			result["children"] = views
		}
		return result, nil
	}, func(a *list) []InputWarning {
		warnings := NormalizeEnum("state", &a.State, jobStates...)
		return append(warnings, NormalizeEnum("kind", &a.Kind, jobKinds...)...)
	})
	r.SetProjector("job_list", projectJobList)
}

// Keep the wildcard distinct from a literal ID in an explicit list.
type markSelection struct {
	all bool
	ids []string
}

func (s *markSelection) UnmarshalJSON(raw []byte) error {
	*s = markSelection{}
	if len(raw) > 0 && raw[0] == '"' {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		s.all = value == "*"
		return nil
	}
	return json.Unmarshal(raw, &s.ids)
}

func (s markSelection) MarshalJSON() ([]byte, error) {
	if s.all {
		return json.Marshal("*")
	}
	return json.Marshal(s.ids)
}

func addJobMarkRead(r *Registry, m *jobs.Manager) {
	type mark struct {
		IDs markSelection `json:"ids"`
	}
	Register(r, "job_mark_read", prompts.ToolDescription("job_mark_read"), map[string]any{
		"ids": map[string]any{"anyOf": []map[string]any{jobIDsProperty(), Property("string", "*")}},
	}, []string{"ids"}, func(a mark) error {
		if !a.IDs.all && len(a.IDs.ids) == 0 {
			return errors.New(prompts.ToolJobMarkSelection)
		}
		return nil
	}, func(_ context.Context, x Execution, a mark) (any, error) {
		if a.IDs.all {
			return map[string]any{"marked_count": m.MarkAllRead(x.Actor)}, nil
		}
		ids := jobIDSet(a.IDs.ids)
		if err := m.MarkRead(x.Actor, ids); err != nil {
			if errors.Is(err, jobs.ErrRunning) {
				return nil, Fail("invalid_input", err.Error())
			}
			return nil, jobToolError(err)
		}
		return map[string]any{"marked_count": len(ids)}, nil
	})
	r.SetProjector("job_mark_read", func(p Projection) string { return p.FieldsText("marked_count") })
}

// jobCursor normalizes integer offsets to the capture layer's cursor syntax
// without rounding through a floating-point JSON value.
type jobCursor string

func (c *jobCursor) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, (*string)(c))
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < 0 {
		return errors.New(prompts.ToolJobCursor)
	}
	*c = jobCursor(strconv.FormatInt(n, 10))
	return nil
}

func addJobRead(r *Registry, m *jobs.Manager) {
	type read struct {
		ID            string    `json:"job_id"`
		Cursor        jobCursor `json:"cursor,omitempty"`
		TailLines     *int      `json:"tail_lines,omitempty"`
		Stream        string    `json:"stream,omitempty"`
		Grep          string    `json:"grep,omitempty"`
		Literal       bool      `json:"literal,omitempty"`
		CaseSensitive *bool     `json:"case_sensitive,omitempty"`
		Limit         *int      `json:"limit_bytes,omitempty"`
		StripANSI     *bool     `json:"strip_ansi,omitempty"`
	}
	readOptions := func(a read) jobs.ReadOptions {
		return jobs.ReadOptions{
			Stream: a.Stream, Cursor: string(a.Cursor), TailLines: a.TailLines, Limit: intDefault(a.Limit, 16384),
			Grep: a.Grep, Literal: a.Literal, IgnoreCase: a.CaseSensitive != nil && !*a.CaseSensitive, StripANSI: a.StripANSI,
		}
	}
	Register(r, "job_read", prompts.ToolDescription("job_read"), map[string]any{
		"job_id": Property("string"), "tail_lines": map[string]any{"type": "integer", "minimum": 0},
		"cursor": map[string]any{"anyOf": []map[string]any{{"type": "integer", "minimum": 0}, Property("string")}},
		"stream": Property("string", "stdout", "stderr", "both"), "grep": Property("string"), "literal": Property("boolean"),
		"case_sensitive": Property("boolean"), "limit_bytes": IntegerRange(1, 65536), "strip_ansi": Property("boolean"),
	}, []string{"job_id"}, func(a read) error {
		if e := Required("job_id", a.ID); e != nil {
			return e
		}
		return readOptions(a).Validate()
	}, func(ctx context.Context, x Execution, a read) (any, error) {
		v, e := m.Read(ctx, x.Actor, a.ID, readOptions(a))
		if e != nil {
			return nil, jobToolError(e)
		}
		return Output{Value: v, JobReceipt: v.Receipt()}, nil
	}, func(a *read) []InputWarning { return NormalizeEnum("stream", &a.Stream, "stdout", "stderr", "both") })
	r.SetProjector("job_read", projectJobRead)
}

func addJobStop(r *Registry, m *jobs.Manager, children ChildController) {
	type stop struct {
		ID    string `json:"job_id,omitempty"`
		Child string `json:"child_id,omitempty"`
	}
	Register(r, "job_stop", prompts.ToolDescription("job_stop"), map[string]any{"job_id": Property("string"), "child_id": Property("string")}, nil, func(a stop) error {
		if (a.ID == "") == (a.Child == "") {
			return Fail("invalid_arguments", prompts.ToolJobStopIdentifier)
		}
		return nil
	}, func(ctx context.Context, x Execution, a stop) (any, error) {
		if a.Child != "" {
			if children == nil {
				return nil, Fail("not_found", prompts.ToolNoCodingChildren)
			}
			return children.StopChild(ctx, x.Actor, a.Child)
		}
		return stopJob(m, x.Actor, a.ID)
	})
	r.SetProjector("job_stop", projectJobStop)
}

// AddChildJobStop exposes only job control, never the parent-only child_id codec.
func AddChildJobStop(r *Registry, m *jobs.Manager) {
	type stop struct {
		ID string `json:"job_id"`
	}
	Register(r, "job_stop", prompts.ToolDescription("job_stop"), map[string]any{
		"job_id": Property("string"),
	}, []string{"job_id"}, func(a stop) error {
		return Required("job_id", a.ID)
	}, func(_ context.Context, x Execution, a stop) (any, error) {
		return stopJob(m, x.Actor, a.ID)
	})
	r.SetProjector("job_stop", projectJobStop)
}

func stopJob(m *jobs.Manager, actor, id string) (any, error) {
	v, err := m.Stop(actor, id)
	if err != nil {
		return nil, Fail("not_found", err.Error())
	}
	return map[string]any{"job_id": v.ID, "kind": v.Kind, "label": v.ReferenceLabel(), "status": v.Status}, nil
}
