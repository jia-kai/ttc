package session

import "ttc/internal/jobs"

// LiveJobs returns copied metadata for running jobs across all actors, oldest
// first, without reading capture buffers.
func (r *Runtime) LiveJobs() []jobs.Snapshot { return r.jobs().Live() }

// ForegroundJobs returns copied metadata for running main-owned foreground
// shells, sorted by job ID.
func (r *Runtime) ForegroundJobs() []jobs.Snapshot { return r.jobs().Foreground("main") }

// JobMetadata returns copied metadata for all jobs visible to main, including
// finished jobs, sorted by job ID and without reading capture buffers.
func (r *Runtime) JobMetadata() []jobs.Snapshot { return r.jobs().Metadata("main") }
