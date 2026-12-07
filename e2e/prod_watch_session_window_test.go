package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type pwSessionWindowMode uint8

const (
	pwNoSession pwSessionWindowMode = iota
	pwActiveSession
	pwInactiveSession
)

// Keep the fixture's wall clock near noon, in a fixed IANA offset. Clipping a
// UTC window at midnight let a session close between two ticks and also made
// distinct windows identical early in the day. Absolute timestamps, polling
// and production clock behavior remain real; only the declared zone changes.
func pwSessionSettings(now time.Time, mode pwSessionWindowMode, fromMin, toMin int) map[string]any {
	if mode == pwNoSession {
		return nil
	}
	offset := 12 - now.UTC().Hour()
	// IANA's Etc/GMT sign is the reverse of the UTC offset.
	zone := fmt.Sprintf("Etc/GMT%+d", -offset)
	local := now.In(time.FixedZone(zone, offset*60*60))
	day := local
	if mode == pwInactiveSession {
		day = day.Add(48 * time.Hour)
	}
	minute := local.Hour()*60 + local.Minute()
	hm := func(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }
	return map[string]any{
		"active_windows": []map[string]any{{"days": []string{strings.ToLower(day.Weekday().String()[:3])},
			"from": hm(minute + fromMin), "to": hm(minute + toMin), "tz": zone}},
		"heartbeat": map[string]any{"metrics": []map[string]any{{"id": "rps", "title": "requests/s", "query": "rps-q", "unit": "req/s"}}},
	}
}

// Use the shipped plan, with only its calendar observation injected. The
// calendar, window parser and route decision are production code; no sleep
// or ambient midnight is required to reproduce the former premature close.
func TestProdWatch_SessionFixtureKeepsItsWindowAcrossUTCMidnight(t *testing.T) {
	t.Parallel()
	wf := compileFixture(t, "prod-watch/main.bot")
	h := newPWHarness(t)
	vars := map[string]any{"workspace_dir": h.ws, "config_path": "prod-watch.json", "mode": "session", "state_dir": ".prod-watch",
		"max_window_minutes": 60, "fetch_timeout_secs": 20, "ingest_lag_seconds": 0, "max_lines": 5000}
	secrets := map[string]string{"grafana_token": h.tokenFile, "webhooks": h.webhooksFile}
	script := pwTool(t, wf, "plan").Script
	const clock = "datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0)"
	if strings.Count(script, clock) != 1 {
		t.Fatal("plan calendar seam changed; update the clock injection")
	}
	for _, stamp := range []string{"2026-12-06T23:59:59Z", "2026-12-31T23:59:59Z", "2026-12-07T00:00:01Z", "2026-12-07T12:00:00Z"} {
		t.Run(stamp, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, stamp)
			if err != nil {
				t.Fatal(err)
			}
			if pwSessionSettings(now, pwNoSession, -120, 120) != nil {
				t.Fatal("absent session produced a window")
			}
			var previousID string
			for _, from := range []int{-120, -60} {
				for _, mode := range []pwSessionWindowMode{pwActiveSession, pwInactiveSession} {
					h.writeConfig(t, func(cfg map[string]any) {
						cfg["session"] = pwSessionSettings(now, mode, from, 120)
					})
					var firstID string
					for _, elapsed := range []time.Duration{0, 2 * time.Second, 30 * time.Minute} {
						at := now.Add(elapsed).Format(time.RFC3339)
						injected := strings.Replace(script, clock, "datetime.datetime.fromisoformat('"+at+"')", 1)
						plan, stderr, err := runPyWhole(t, h.ws, pwSub(t, injected, nil, vars, secrets))
						if err != nil {
							t.Fatalf("plan: %v\n%s", err, stderr)
						}
						if mode == pwInactiveSession {
							if plan["step_back"] != true || plan["poll"] == true {
								t.Fatalf("inactive fixture admitted a tick: %v", plan["summary"])
							}
							continue
						}
						session, _ := plan["session"].(map[string]any)
						id, _ := session["id"].(string)
						if plan["poll"] != true || plan["step_back"] == true || id == "" {
							t.Fatalf("active fixture closed after %s: %v", elapsed, plan["summary"])
						}
						if firstID == "" {
							firstID = id
						} else if id != firstID {
							t.Fatalf("one fixture switched window from %s to %s", firstID, id)
						}
					}
					if mode == pwActiveSession {
						if firstID == previousID {
							t.Fatal("distinct configured windows collapsed to the same ID")
						}
						previousID = firstID
					}
				}
			}
		})
	}
}
