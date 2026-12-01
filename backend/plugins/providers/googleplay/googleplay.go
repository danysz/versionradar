// Package googleplay reads release tracks from the Google Play Developer API (poll only: Play has no release webhooks).
package googleplay

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/danysz/versionradar/backend/core"
)

var baseURL = "https://androidpublisher.googleapis.com"

var httpClient = func(ctx context.Context, cfg map[string]any) (*http.Client, error) {
	return core.GoogleClient(ctx, cfg, "https://www.googleapis.com/auth/androidpublisher")
}

type Plugin struct{ core.Stub }

func (Plugin) Name() string    { return "googleplay" }
func (Plugin) Version() string { return "1.1.0" }

func (Plugin) ConfigFields() []core.Field {
	return []core.Field{
		{
			Key:       "service_account_json",
			Label:     "Service account key (JSON)",
			Help:      "Google Play Console > Users and permissions > Invite service account with View app information (read-only) access",
			Secret:    true,
			Multiline: true,
			JSON:      true,
		},
	}
}

func (Plugin) TargetFields() []core.Field {
	return []core.Field{
		{
			Key:   "package_name",
			Label: "Package name",
			Help:  "Android Application ID from Play Console (e.g. com.example.app)",
		},
		{
			Key:      "track",
			Label:    "Release track (optional)",
			Help:     "production, beta, alpha, or internal (leave empty to track all tracks)",
			Optional: true,
		},
	}
}

type rankedEvent struct {
	trackPrio  int
	statusPrio int
	event      core.DeploymentEvent
}

func trackPriority(track string) int {
	switch strings.ToLower(track) {
	case "production":
		return 4
	case "beta":
		return 3
	case "alpha":
		return 2
	case "internal":
		return 1
	default:
		return 0
	}
}

func statusPriority(status string) int {
	switch status {
	case "completed":
		return 1
	case "inProgress":
		return 2
	case "draft":
		return 3
	default:
		return 0
	}
}

func releaseState(status string, userFraction float64) (string, int) {
	switch status {
	case "completed":
		return core.StatusSuccess, 100
	case "halted":
		return core.StatusFailed, 100
	case "inProgress":
		prog := 65
		if userFraction > 0 && userFraction < 1 {
			prog = int(math.Round(userFraction * 100))
			if prog < 10 {
				prog = 10
			} else if prog > 99 {
				prog = 99
			}
		}
		return core.StatusInProgress, prog
	case "draft":
		return core.StatusInProgress, 20
	default:
		return core.StatusInProgress, 50
	}
}

func errorEvent(productID, extID, msg string) core.DeploymentEvent {
	return core.DeploymentEvent{
		ProductID:  productID,
		ExternalID: extID,
		Platform:   "googleplay",
		Status:     core.StatusFailed,
		Stage:      "error",
		Progress:   100,
		Message:    msg,
		Timestamp:  time.Now().UTC(),
	}
}

func (Plugin) CheckStatus(ctx context.Context, cfg map[string]any) ([]core.DeploymentEvent, error) {
	hc, err := httpClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var out []core.DeploymentEvent
	for _, t := range core.Targets(cfg) {
		productID := core.Str(t, "product")
		pkg := strings.TrimSpace(core.Str(t, "package_name"))
		wantTrack := strings.ToLower(strings.TrimSpace(core.Str(t, "track")))
		if pkg == "" {
			out = append(out, errorEvent(productID, "googleplay-error:"+productID, "package_name is required"))
			continue
		}

		base := strings.TrimRight(baseURL, "/") + "/androidpublisher/v3/applications/" + url.PathEscape(pkg) + "/edits"
		var edit struct {
			ID string `json:"id"`
		}
		if err := core.Do(ctx, hc, http.MethodPost, base, nil, &edit); err != nil {
			out = append(out, errorEvent(productID, "googleplay-error:"+pkg, err.Error()))
			continue
		}

		var resp struct {
			Tracks []struct {
				Track    string `json:"track"`
				Releases []struct {
					Name         string   `json:"name"`
					Status       string   `json:"status"`
					VersionCodes []string `json:"versionCodes"`
					UserFraction float64  `json:"userFraction"`
				} `json:"releases"`
			} `json:"tracks"`
		}
		err := core.Do(ctx, hc, http.MethodGet, fmt.Sprintf("%s/%s/tracks", base, url.PathEscape(edit.ID)), nil, &resp)
		if edit.ID != "" {
			_ = core.Do(ctx, hc, http.MethodDelete, fmt.Sprintf("%s/%s", base, url.PathEscape(edit.ID)), nil, nil)
		}
		if err != nil {
			out = append(out, errorEvent(productID, "googleplay-error:"+pkg, err.Error()))
			continue
		}

		var ranked []rankedEvent
		for _, tr := range resp.Tracks {
			if wantTrack != "" && strings.ToLower(tr.Track) != wantTrack {
				continue
			}
			for _, r := range tr.Releases {
				code := ""
				if len(r.VersionCodes) > 0 {
					code = r.VersionCodes[0]
				}
				status, prog := releaseState(r.Status, r.UserFraction)
				v := r.Name
				if v == "" {
					v = code
				}
				msg := tr.Track + " " + r.Status
				if r.Status == "inProgress" && r.UserFraction > 0 && r.UserFraction < 1 {
					msg += fmt.Sprintf(" (%.0f%% rollout)", r.UserFraction*100)
				}
				ranked = append(ranked, rankedEvent{
					trackPrio:  trackPriority(tr.Track),
					statusPrio: statusPriority(r.Status),
					event: core.DeploymentEvent{
						ProductID:  productID,
						ExternalID: tr.Track + ":" + code,
						Platform:   "googleplay",
						Status:     status,
						Version:    v,
						Stage:      tr.Track + ":" + r.Status,
						Progress:   prog,
						Message:    msg,
					},
				})
			}
		}

		sort.SliceStable(ranked, func(i, j int) bool {
			if ranked[i].trackPrio != ranked[j].trackPrio {
				return ranked[i].trackPrio < ranked[j].trackPrio
			}
			return ranked[i].statusPrio < ranked[j].statusPrio
		})

		now := time.Now().UTC()
		for idx, re := range ranked {
			re.event.Timestamp = now.Add(time.Duration(idx) * time.Millisecond)
			out = append(out, re.event)
		}
	}
	return out, nil
}

func (Plugin) WebhookPlan(_ string, _ string, _ map[string]any) core.WebhookStatus {
	return core.WebhookStatus{
		Plugin:      "googleplay",
		Kind:        "provider",
		Supported:   false,
		Automatable: false,
		Note:        "Google Play does not offer release status webhooks. VersionRadar polls release tracks automatically every 5 minutes and on manual sync.",
	}
}

func (Plugin) ConnectWebhook(context.Context, map[string]any, map[string]any, string, string) (string, error) {
	return "", errors.New("google play does not support release webhooks (poll-only)")
}
