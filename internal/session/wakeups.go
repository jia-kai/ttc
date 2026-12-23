package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"ttc/internal/history"
	"ttc/internal/prompts"
	"ttc/internal/render"
	"ttc/internal/tool"
)

const maxWakeupSeconds = 365 * 24 * 60 * 60

type wakeupSchedule struct {
	Name    string  `json:"name"`
	Message string  `json:"message"`
	At      *string `json:"at,omitempty"`
	Delay   *int    `json:"delay_seconds,omitempty"`
	Repeat  *int    `json:"repeat_seconds,omitempty"`
}

type wakeup struct {
	ID             string `json:"wakeup_id"`
	Name           string `json:"name"`
	Message        string `json:"message"`
	Status         string `json:"status"`
	NextAt         string `json:"next_at,omitempty"`
	Repeat         int    `json:"repeat_seconds,omitempty"`
	Fired          int    `json:"fired_count"`
	Last           string `json:"last_result,omitempty"`
	cancel         context.CancelFunc
	done           chan struct{} // Joins timer callbacks as well as the scheduler goroutine.
	changed        chan struct{} // Buffered reschedule signal; mutable state is protected by wakeups.mu.
	actor          string        // Immutable scheduler actor ID; names are resolved by the frontend.
	startupText    string        // Immutable startup Markdown, preserving original option omission.
	nextAt         time.Time     // Exact next deadline, without the display timestamp's second rounding.
	deliveredCount int           // Last admitted firing; later firings remain pending.
}
type wakeups struct {
	ctx     context.Context
	mu      sync.Mutex
	items   map[string]*wakeup
	notify  func(wakeup)
	release func(string, <-chan struct{}) // Removes completed ownership registration after publication.
	wg      sync.WaitGroup
	closed  bool
}

// wakeupView keeps routine inspection independent of reminder-body size.
type wakeupView struct {
	ID           string `json:"wakeup_id"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	NextAt       string `json:"next_at,omitempty"`
	Repeat       int    `json:"repeat_seconds,omitempty"`
	Fired        int    `json:"fired_count"`
	Last         string `json:"last_result,omitempty"`
	Message      string `json:"message,omitempty"`
	StartupNotes string `json:"startup_notes,omitempty"`
}

func (w wakeup) listView(details bool) wakeupView {
	v := wakeupView{ID: w.ID, Name: w.Name, Status: w.Status, NextAt: w.NextAt, Repeat: w.Repeat, Fired: w.Fired, Last: w.Last}
	if details {
		v.Message, v.StartupNotes = w.Message, w.startupText
	}
	return v
}

func newWakeups(ctx context.Context, notify func(wakeup)) *wakeups {
	return &wakeups{ctx: ctx, items: map[string]*wakeup{}, notify: notify}
}
func (w *wakeups) schedule(a wakeupSchedule, actor string, at time.Time) (wakeup, error) {
	// Build the immutable inspection text before publication, independent of the
	// decoded call's optional-argument pointers and later inspection refreshes.
	startup, err := json.Marshal(a)
	if err != nil {
		return wakeup{}, fmt.Errorf(prompts.WakeupEncodeStartup, err)
	}
	startupText := prompts.TimerStartupHeading + render.Fence(string(startup), "json")
	repeat := 0
	if a.Repeat != nil {
		repeat = *a.Repeat
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return wakeup{}, errors.New(prompts.RuntimeEnded)
	}
	for _, v := range w.items {
		if v.Name == a.Name && v.Status == "scheduled" {
			w.mu.Unlock()
			return wakeup{}, errors.New(prompts.WakeupNameActive)
		}
	}
	ctx, cancel := context.WithCancel(w.ctx)
	v := &wakeup{ID: history.NewID("wake"), Name: a.Name, Message: a.Message, Status: "scheduled", NextAt: at.UTC().Format(time.RFC3339), Repeat: repeat, cancel: cancel, changed: make(chan struct{}, 1), actor: actor, startupText: startupText, nextAt: at}
	v.done = make(chan struct{})
	w.items[v.ID] = v
	w.wg.Add(1)
	initial := *v
	w.notify(initial)
	w.mu.Unlock()
	go func() {
		defer w.wg.Done()
		defer func() {
			close(v.done)
			if w.release != nil {
				w.release(actor, v.done)
			}
		}()
		for {
			w.mu.Lock()
			next := v.nextAt
			w.mu.Unlock()
			timer := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-v.changed:
				timer.Stop()
				continue
			case <-timer.C:
			}
			w.mu.Lock()
			if w.closed || v.Status != "scheduled" {
				w.mu.Unlock()
				return
			}
			// An old timer may become ready concurrently with an update. The
			// current deadline, checked under the mutation lock, decides firing.
			if time.Now().Before(v.nextAt) {
				w.mu.Unlock()
				continue
			}
			v.Fired++
			repeat := v.Repeat
			if repeat == 0 {
				v.Status = "fired"
				v.NextAt = ""
				v.nextAt = time.Time{}
			} else {
				next = time.Now().Add(time.Duration(repeat) * time.Second)
				v.NextAt = next.UTC().Format(time.RFC3339)
				v.nextAt = next
			}
			snapshot := *v
			w.notify(snapshot)
			w.mu.Unlock()
			if repeat == 0 {
				return
			}
		}
	}()
	return initial, nil
}
func (w *wakeups) list() []wakeup {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]wakeup, 0, len(w.items))
	for _, v := range w.items {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func (w *wakeups) deliveredThrough(id string, fired int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v := w.items[id]; v != nil {
		if fired > v.deliveredCount {
			v.deliveredCount = fired
		}
		if v.deliveredCount >= v.Fired {
			v.Last = "delivered"
		}
	}
}
func (w *wakeups) stop(actor, id, name string) (wakeup, error) {
	w.mu.Lock()
	if v := w.findActiveLocked(actor, id, name); v != nil {
		v.Status = "cancelled"
		v.NextAt = ""
		v.nextAt = time.Time{}
		v.cancel()
		snapshot := *v
		w.notify(snapshot)
		w.mu.Unlock()
		return snapshot, nil
	}
	w.mu.Unlock()
	return wakeup{}, errors.New("not_found")
}

func (w *wakeups) findActiveLocked(actor, id, name string) *wakeup {
	eligible := func(v *wakeup) bool {
		return v != nil && v.Status == "scheduled" && (name == "" || v.Name == name) && (actor == "main" || actor == v.actor)
	}
	if id != "" {
		v := w.items[id]
		if eligible(v) {
			return v
		}
		return nil
	}
	if name != "" {
		for _, v := range w.items {
			if eligible(v) {
				return v
			}
		}
	}
	return nil
}
func (w *wakeups) close() {
	w.mu.Lock()
	w.closed = true
	for _, v := range w.items {
		v.cancel()
	}
	w.mu.Unlock()
	w.wg.Wait()
	w.mu.Lock()
	w.items = map[string]*wakeup{}
	w.mu.Unlock()
}
func (r *Runtime) addWakeupTools() {
	r.addWakeupUpdateTool()
	tool.Register(r.Tools, "wakeup_schedule", prompts.ToolDescription("wakeup_schedule"), map[string]any{"name": tool.Property("string"), "message": tool.Property("string"), "at": tool.Property("string"), "delay_seconds": tool.IntegerRange(0, maxWakeupSeconds), "repeat_seconds": tool.IntegerRange(1, maxWakeupSeconds)}, []string{"name", "message"}, func(a wakeupSchedule) error {
		if e := tool.Required("name", a.Name); e != nil {
			return e
		}
		if e := tool.Required("message", a.Message); e != nil {
			return e
		}
		if (a.At == nil) == (a.Delay == nil) {
			return errors.New(prompts.WakeupTimeRequired)
		}
		if a.At != nil {
			if _, e := time.Parse(time.RFC3339, *a.At); e != nil {
				return fmt.Errorf(prompts.WakeupInvalidTimestamp, e)
			}
		}
		return nil
	}, func(ctx context.Context, x tool.Execution, a wakeupSchedule) (any, error) {
		at := time.Now()
		if a.At != nil {
			at, _ = time.Parse(time.RFC3339, *a.At)
		} else {
			at = at.Add(time.Duration(*a.Delay) * time.Second)
		}
		v, e := r.timers.schedule(a, x.Actor, at)
		if e != nil {
			return nil, e
		}
		cancel := func() { _, _ = r.timers.stop(x.Actor, v.ID, "") }
		if !r.jobs().RegisterOwned(x.Actor, cancel, v.done) {
			cancel()
			<-v.done
			return nil, errors.New(prompts.RuntimeEnded)
		}
		return map[string]any{"wakeup_id": v.ID, "name": v.Name, "next_at": v.NextAt, "repeat_seconds": v.Repeat, "status": v.Status}, nil
	})
	r.Tools.SetProjector("wakeup_schedule", func(p tool.Projection) string {
		return p.FieldsText("wakeup_id", "name", "status", "next_at", "repeat_seconds")
	})
	type list struct {
		Details bool `json:"details,omitempty"`
	}
	tool.Register(r.Tools, "wakeup_list", prompts.ToolDescription("wakeup_list"), map[string]any{"details": tool.Property("boolean")}, nil, func(list) error { return nil }, func(ctx context.Context, x tool.Execution, a list) (any, error) {
		views := make([]wakeupView, 0)
		for _, timer := range r.timers.list() {
			if x.Actor != "main" && timer.actor != x.Actor {
				continue
			}
			views = append(views, timer.listView(a.Details))
		}
		return map[string]any{"wakeups": views}, nil
	})
	r.Tools.SetProjector("wakeup_list", projectWakeupList)
	type stop struct {
		ID   *string `json:"wakeup_id,omitempty"`
		Name *string `json:"name,omitempty"`
	}
	tool.Register(r.Tools, "wakeup_cancel", prompts.ToolDescription("wakeup_cancel"), map[string]any{"wakeup_id": tool.Property("string"), "name": tool.Property("string")}, nil, func(a stop) error {
		if a.ID == nil && a.Name == nil {
			return errors.New(prompts.WakeupCancelIdentity)
		}
		if a.ID != nil {
			if err := tool.Required("wakeup_id", *a.ID); err != nil {
				return err
			}
		}
		if a.Name != nil {
			if err := tool.Required("name", *a.Name); err != nil {
				return err
			}
		}
		return nil
	}, func(ctx context.Context, x tool.Execution, a stop) (any, error) {
		id, name := "", ""
		if a.ID != nil {
			id = *a.ID
		}
		if a.Name != nil {
			name = *a.Name
		}
		v, e := r.timers.stop(x.Actor, id, name)
		if e != nil {
			return nil, tool.Fail("not_found", prompts.WakeupCancelNotFound)
		}
		return map[string]any{"wakeup_id": v.ID, "status": v.Status}, nil
	})
	r.Tools.SetProjector("wakeup_cancel", func(p tool.Projection) string {
		return p.FieldsText("wakeup_id", "status")
	})
}

func projectWakeupList(p tool.Projection) string {
	var wakeups []map[string]json.RawMessage
	if err := json.Unmarshal(p.Fields["wakeups"], &wakeups); err != nil {
		return ""
	}
	if len(wakeups) == 0 {
		return "wakeups: []"
	}
	var text strings.Builder
	text.WriteString("wakeups:")
	for _, wakeup := range wakeups {
		row := (tool.Projection{Fields: wakeup}).FieldsText("wakeup_id", "name", "status", "next_at", "repeat_seconds", "fired_count", "last_result", "message")
		text.WriteString("\n- ")
		text.WriteString(strings.ReplaceAll(row, "\n", "\n  "))
	}
	return text.String()
}
