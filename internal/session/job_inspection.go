package session

import "ttc/internal/jobs"

// LiveJobs returns copied metadata for running jobs across all actors, oldest
// first, without reading capture buffers.
func (r *Runtime) LiveJobs() []jobs.Snapshot { return r.jobs().Live() }

// ForegroundJobs returns copied metadata for running main-owned foreground
// shells, sorted by job ID.
func (r *Runtime) ForegroundJobs() []jobs.Snapshot { return r.jobs().Foreground("main") }

// JobMetadata returns the jobs picker inventory in ID order without reading
// capture buffers. It includes finished jobs but excludes frozen job lists.
func (r *Runtime) JobMetadata() []jobs.Snapshot { return r.jobs().Metadata("main") }
