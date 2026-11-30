// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeDocker = "/api/endpoints/1/docker/v1.47"

type fakeConfig struct {
	ID     string
	Name   string
	Labels map[string]string
	Data   string
	RCID   int
}

// fakeConfigPortainer is a minimal Portainer API for the config tests.
type fakeConfigPortainer struct {
	t              *testing.T
	server         *httptest.Server
	mu             sync.Mutex
	calls          []string
	configs        map[string]*fakeConfig
	teams          []portainerTeam
	rcUpdates      map[int]ResourceControl
	createNoRC     bool
	nextConfig     int
	nextRC         int
}

func newFakeConfigPortainer(t *testing.T) *fakeConfigPortainer {
	f := &fakeConfigPortainer{
		t:              t,
		configs:        map[string]*fakeConfig{},
		teams:          []portainerTeam{{ID: 3, Name: "DevOps"}, {ID: 7, Name: "QA"}},
		rcUpdates:      map[int]ResourceControl{},
		nextConfig:     100,
		nextRC:         500,
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeConfigPortainer) addConfig(id, name string, data string, labels map[string]string, rcID int) {
	f.configs[id] = &fakeConfig{ID: id, Name: name, Labels: labels, Data: base64.StdEncoding.EncodeToString([]byte(data)), RCID: rcID}
}

func (f *fakeConfigPortainer) configByName(name string) *fakeConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cfg := range f.configs {
		if cfg.Name == name {
			return cfg
		}
	}
	return nil
}

func (f *fakeConfigPortainer) countCalls(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

func (f *fakeConfigPortainer) mutatingCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !strings.HasPrefix(c, http.MethodGet+" ") {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeConfigPortainer) configJSON(cfg *fakeConfig) map[string]any {
	out := map[string]any{
		"ID":   cfg.ID,
		"Spec": map[string]any{"Name": cfg.Name, "Labels": cfg.Labels, "Data": cfg.Data},
	}
	if cfg.RCID != 0 {
		out["Portainer"] = map[string]any{"ResourceControl": map[string]any{"Id": cfg.RCID}}
	}
	return out
}

func writeFakeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set(contentTypeHeader, contentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeConfigPortainer) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)

	path := r.URL.Path
	parts := strings.Split(strings.Trim(path, "/"), "/")

	switch {
	case r.Method == http.MethodGet && path == "/api/endpoints":
		writeFakeJSON(w, http.StatusOK, []portainerEndpoint{{ID: 1, Name: "primary"}, {ID: 2, Name: "primary-dr"}})
	case r.Method == http.MethodGet && path == "/api/teams":
		writeFakeJSON(w, http.StatusOK, f.teams)
	case r.Method == http.MethodGet && path == fakeDocker+"/configs":
		var filters struct {
			Name []string `json:"name"`
		}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		out := []map[string]any{}
		for _, cfg := range f.configs {
			if len(filters.Name) == 0 || strings.HasPrefix(cfg.Name, filters.Name[0]) {
				out = append(out, f.configJSON(cfg))
			}
		}
		writeFakeJSON(w, http.StatusOK, out)
	case r.Method == http.MethodPost && path == fakeDocker+"/configs/create":
		var spec struct {
			Name   string            `json:"Name"`
			Labels map[string]string `json:"Labels"`
			Data   string            `json:"Data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			writeFakeJSON(w, http.StatusBadRequest, map[string]any{"message": err.Error()})
			return
		}
		f.nextConfig++
		f.nextRC++
		id := "cfg-" + strconv.Itoa(f.nextConfig)
		f.configs[id] = &fakeConfig{ID: id, Name: spec.Name, Labels: spec.Labels, Data: spec.Data, RCID: f.nextRC}
		created := map[string]any{"ID": id}
		if !f.createNoRC {
			created["Portainer"] = map[string]any{"ResourceControl": map[string]any{"Id": f.nextRC}}
		}
		writeFakeJSON(w, http.StatusCreated, created)
	case r.Method == http.MethodGet && path == fakeDocker+"/services":
		writeFakeJSON(w, http.StatusOK, []any{})
	case r.Method == http.MethodPut && len(parts) == 3 && parts[1] == "resource_controls":
		id, _ := strconv.Atoi(parts[2])
		var body ResourceControl
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.rcUpdates[id] = body
		writeFakeJSON(w, http.StatusOK, map[string]any{"Id": id})
	case r.Method == http.MethodPost && path == "/api/resource_controls":
		var body struct {
			ResourceID string `json:"resourceID"`
			Type       int    `json:"type"`
			ResourceControl
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Type != configResourceType {
			f.t.Errorf("resource control type %d, want %d", body.Type, configResourceType)
		}
		if cfg, ok := f.configs[body.ResourceID]; ok && cfg.RCID != 0 {
			writeFakeJSON(w, http.StatusConflict, map[string]any{"message": "resource control already exists"})
			return
		}
		f.nextRC++
		if cfg, ok := f.configs[body.ResourceID]; ok {
			cfg.RCID = f.nextRC
		}
		f.rcUpdates[f.nextRC] = body.ResourceControl
		writeFakeJSON(w, http.StatusOK, map[string]any{"Id": f.nextRC})
	default:
		f.t.Errorf("unexpected request: %s %s", r.Method, path)
		writeFakeJSON(w, http.StatusInternalServerError, map[string]any{"message": "unexpected request"})
	}
}

func TestGetConfig_ExactNameOnly(t *testing.T) {
	f := newFakeConfigPortainer(t)
	f.addConfig("cfg-1", "app-config", "data", nil, 0)
	f.addConfig("cfg-2", "app-config-extra", "data2", nil, 0)
	c := newTestClient(t, f.server.Client(), f.server.URL, "primary")

	cfg, err := c.getConfig(context.Background(), 1, "app-config")
	if err != nil || cfg == nil || cfg.ID != "cfg-1" {
		t.Fatalf("expected cfg-1, got %+v, %v", cfg, err)
	}

	cfg, err = c.getConfig(context.Background(), 1, "app")
	if err != nil || cfg != nil {
		t.Fatalf("prefix-only match must not be returned, got %+v, %v", cfg, err)
	}
}

func TestWaitForStackRunning_FailsWithoutServices(t *testing.T) {
	f := newFakeConfigPortainer(t)
	c := newTestClient(t, f.server.Client(), f.server.URL, "primary")
	c.StackName = "empty"

	err := c.WaitForStackRunning(context.Background(), 1, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "has no services") {
		t.Fatalf("expected no services error, got %v", err)
	}
}
