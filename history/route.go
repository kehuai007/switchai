package history

import (
	"database/sql"
	"encoding/json"
	"strings"
)

// Attempt is one-based for an outbound request. Zero denotes a skipped target.
// Keep only routing metadata here, never headers, error bodies or image data.
type RouteStep struct {
	Target        int    `json:"target"`
	Attempt       int    `json:"attempt"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Protocol      string `json:"protocol"`
	OffsetMS      int64  `json:"offset_ms"`
	DurationMS    int64  `json:"duration_ms"`
	Status        int    `json:"status"`
	Reason        string `json:"reason"`
	Images        int    `json:"images"`
	OutputStarted bool   `json:"output_started,omitempty"`
	TotalTokens   int    `json:"total_tokens,omitempty"`
}

type RouteSummary struct {
	AttemptCount int    `json:"attempt_count"`
	SwitchCount  int    `json:"switch_count"`
	RouteFlags   string `json:"route_flags"`
}

// Thin side table: no rewrite of historical multi-megabyte records on upgrade.
const routeSchema = `
CREATE TABLE IF NOT EXISTS history_routes(
 request_id TEXT PRIMARY KEY, attempts INTEGER NOT NULL, switches INTEGER NOT NULL,
 route_flags TEXT NOT NULL, steps TEXT NOT NULL
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS history_routes_cleanup AFTER DELETE ON history
BEGIN DELETE FROM history_routes WHERE request_id=OLD.id; END;`
const routeJoin = " LEFT JOIN history_routes ON history_routes.request_id=history.id"
const routeColumns = "COALESCE(attempts,0),COALESCE(switches,0),COALESCE(route_flags,'')"

func (r *RequestRecord) summarizeRoute() {
	var flags []string
	r.RouteSummary = RouteSummary{}
	last := -1
	previousReason := ""
	for _, step := range r.Route {
		if step.Attempt > 0 {
			r.AttemptCount++
			if last != -1 && last != step.Target {
				r.SwitchCount++
				if previousReason == "image_unsupported" {
					flags = append(flags, "image_switched")
				}
			}
			last = step.Target
			previousReason = step.Reason
			if step.Attempt > 1 {
				flags = append(flags, "retried")
			}
		}
		flags = append(flags, step.Reason)
		if step.Reason == "http_408" || step.Reason == "http_504" {
			flags = append(flags, "timeout")
		}
	}
	if r.SwitchCount > 0 {
		flags = append(flags, "switched")
	}
	if len(r.Route) > 0 {
		if r.StatusCode >= 400 {
			flags = append(flags, "failed")
		}
		r.RouteFlags = strings.Join(flags, ",")
	}
}

func saveRoute(tx *sql.Tx, r *RequestRecord) error {
	if len(r.Route) == 0 {
		return nil
	}
	r.summarizeRoute()
	data, err := json.Marshal(r.Route)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO history_routes(request_id,attempts,switches,route_flags,steps) VALUES(?,?,?,?,?)", r.ID, r.AttemptCount, r.SwitchCount, r.RouteFlags, string(data))
	return err
}
