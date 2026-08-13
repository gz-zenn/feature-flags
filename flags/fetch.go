package flags

import (
	"context"
	"encoding/json"
	"net/http"
)

// FetchConfigs pulls a list of flag configs from a flag service or
// config store and returns them keyed by flag key.
func FetchConfigs(ctx context.Context, url string) (map[string]FlagConfig, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var payload struct {
		Flags []FlagConfig `json:"flags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	out := make(map[string]FlagConfig, len(payload.Flags))
	for _, fc := range payload.Flags {
		out[fc.Key] = fc
	}
	return out, nil
}
