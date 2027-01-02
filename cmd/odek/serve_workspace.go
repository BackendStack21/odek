package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/maintenance"
	"github.com/BackendStack21/odek/internal/schedule"
)

// workspaceCapabilities is additive: clients must tolerate missing features.
func workspaceCapabilities() map[string]any {
	return map[string]any{"version": 1, "features": map[string]bool{"media_uploads": true, "artifact_previews": true, "tool_identity": true, "tool_outcomes": true, "skill_review": true, "schedules": true, "maintenance": true, "tool_schemas": true, "run_limits": true, "recovery": true, "turn_settled": true, "permissions": true, "decision_receipts": true, "schedule_preview": true}, "result_renderers": []string{"code", "diff", "terminal", "search", "json", "sources", "text"}}
}
func handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeAPIJSON(w, 200, workspaceCapabilities())
}

// handleSchedules shares the CLI store and file locks. serve manages definitions;
// a scheduler daemon or Telegram host executes them and publishes runtime state.
func handleSchedules(home string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		store, err := schedule.NewStoreAt(home)
		if err != nil {
			http.Error(w, "schedule store unavailable", 500)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/schedules")
		id = strings.TrimPrefix(id, "/")
		if r.Method == http.MethodGet {
			jobs, err := store.List()
			if err != nil {
				http.Error(w, "cannot read schedules", 500)
				return
			}
			states, err := store.LoadState()
			if err != nil {
				http.Error(w, "cannot read schedule state", 500)
				return
			}
			if jobs == nil {
				jobs = []schedule.Job{}
			}
			next := map[string]time.Time{}
			for _, j := range jobs {
				if at := nextFire(j); !at.IsZero() {
					next[j.ID] = at
				}
			}
			writeAPIJSON(w, 200, map[string]any{"jobs": jobs, "states": states, "next": next, "execution_host": "schedule daemon or Telegram", "host_health": schedule.ReadHostHealth(home, time.Now())})
			return
		}
		if r.Method == http.MethodDelete {
			if id == "" {
				http.Error(w, "schedule id required", 400)
				return
			}
			if err := store.Remove(id); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			w.WriteHeader(204)
			return
		}
		var job schedule.Job
		// Room for the editor's limits in multi-byte text (up to 4 bytes per
		// character) plus the other fields.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&job); err != nil {
			http.Error(w, "invalid schedule", 400)
			return
		}
		job, err = saveSchedule(store, id, job)
		if err != nil {
			code := 400
			if errors.Is(err, errScheduleNotFound) {
				code = 404
			}
			http.Error(w, err.Error(), code)
			return
		}
		writeAPIJSON(w, 200, job)
	}
}

// nextFire returns when an enabled job fires next, or the zero time.
func nextFire(j schedule.Job) time.Time {
	if !j.Enabled {
		return time.Time{}
	}
	loc := time.UTC
	if j.Timezone != "" {
		if l, err := time.LoadLocation(j.Timezone); err == nil {
			loc = l
		}
	}
	expr, err := schedule.ParseInLocation(j.Cron, loc)
	if err != nil {
		return time.Time{}
	}
	return expr.Next(time.Now())
}

var errScheduleNotFound = errors.New("schedule not found")

// saveSchedule stores a job that the operator edited: a new one if id is
// empty, or else in place of the one with that id.
func saveSchedule(store *schedule.Store, id string, job schedule.Job) (schedule.Job, error) {
	// Characters, not bytes: the editor's maxLength counts UTF-16 units,
	// never fewer than the characters, so everything it accepts fits.
	if utf8.RuneCountInString(job.Task) > 32000 || utf8.RuneCountInString(job.Name) > 200 {
		return job, errors.New("schedule too large")
	}
	if id == "" {
		job.ID, job.CreatedAt = "", time.Time{}
		return store.Add(job)
	}
	job.ID, job.CreatedAt = id, time.Time{}
	updated, found, err := store.UpdateExisting(job)
	if err != nil {
		return job, err
	}
	if !found {
		return job, errScheduleNotFound
	}
	return updated, nil
}

// Maintenance uses only the operator-resolved policy; request bodies cannot
// broaden retention or choose a filesystem root.
func handleMaintenance(home string, resolved config.ResolvedConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeAPIJSON(w, 200, map[string]any{"policy": resolved.Maintenance, "description": "Cleanup uses the server's retention policy. Zero retention keeps that category indefinitely."})
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Confirm string `json:"confirm"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil || body.Confirm != "cleanup" {
			http.Error(w, "type cleanup to confirm retention cleanup", 400)
			return
		}
		report, err := maintenance.Sweep(r.Context(), filepath.Clean(home), resolved.Maintenance)
		if err != nil {
			writeAPIJSON(w, 500, map[string]any{"error": "cleanup partially failed", "report": report})
			return
		}
		writeAPIJSON(w, 200, report)
	}
}
